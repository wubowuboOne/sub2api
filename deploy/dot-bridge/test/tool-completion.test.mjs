import test from "node:test"
import assert from "node:assert/strict"
import { performance } from "node:perf_hooks"
import { createServer } from "node:http"
import { once } from "node:events"
import { AeonChildSessionManager } from "../lib/aeon-client.mjs"
import { executeProtocolRequest, parseResponsesRequest } from "../lib/translator.mjs"
import { RPC_METHODS } from "../lib/constants.mjs"

const model = "gpt-6.1-sol"
const cred = { accessToken: "synthetic-token", accountId: "fixture-latency", sessionScope: "73:19" }
const frame = (name, params) => ({ result: { notification: { [name]: { params } } } })
const terminal = frame("turnCompleted", { threadId: "thread-latency", turn: { id: "turn-latency", status: "TURN_STATUS_COMPLETED" } })
const output = frame("itemAgentMessageDelta", { threadId: "thread-latency", turnId: "turn-latency", itemId: "msg-latency", delta: "NEXT_READY" })
function finishedStream() {
  return new Response([output, terminal].map(x => JSON.stringify(x) + "\n").join(""),
    { headers: { "content-type": "application/x-ndjson" } })
}
function fixture({ pending = false, attachFailure = false, deliveryFailure = false } = {}) {
  const manager = new AeonChildSessionManager()
  const calls = []
  let releaseHeaders, attachStarted = false, cancelled = false
  if (pending) manager.registerPendingToolCalls({
    cred, threadId: "thread-latency", turnId: "turn-latency", model, appliedServiceTier: "fast",
    calls: [{ callId: "call_exec", requestId: "req_exec", name: "exec_command" }],
    answeredRequestIds: new Set(),
  })
  const fetchImpl = async (_url, init) => {
    const { method, request } = JSON.parse(init.body)
    calls.push({ method, request })
    if (method === RPC_METHODS.PREWARM) return Response.json({ thread: { id: "thread-latency", model } })
    if (method === RPC_METHODS.ATTACH) {
      attachStarted = true
      return new Promise((resolve, reject) => {
        releaseHeaders = () => resolve(attachFailure
          ? Response.json({ message: "attach denied" }, { status: 403 }) : finishedStream())
        const abort = () => { cancelled = true; reject(new DOMException("Aborted", "AbortError")) }
        if (init.signal?.aborted) abort()
        else init.signal?.addEventListener("abort", abort, { once: true })
      })
    }
    if (method === RPC_METHODS.ADD_USER_MESSAGE || method === RPC_METHODS.RESPOND_SERVER_REQUEST) {
      assert.ok(attachStarted, "Attach request must already be started")
      if (deliveryFailure) return Response.json({ message: "delivery uncertain" }, { status: 503 })
      releaseHeaders()
      return Response.json(method === RPC_METHODS.ADD_USER_MESSAGE
        ? { turn: { id: "turn-latency", status: "TURN_STATUS_IN_PROGRESS" }, admissionOutcome: "ADD_USER_MESSAGE_RESPONSE_ADMISSION_OUTCOME_STARTED" }
        : {})
    }
    throw new Error("Unexpected RPC " + method)
  }
  return { manager, calls, fetchImpl, cancelled: () => cancelled }
}
async function boundedResponse(parsed, f) {
  const controller = new AbortController()
  // This deadline is a regression assertion, not a production completion timer.
  const promise = executeProtocolRequest(parsed, cred, {
    sessionManager: f.manager, fetchImpl: f.fetchImpl, warmPool: false, signal: controller.signal,
  }).then(async response => ({ response, body: await response.text() }))
  let timer
  const start = performance.now()
  try {
    const result = await Promise.race([promise, new Promise((_, reject) => {
      timer = setTimeout(() => { controller.abort(); reject(new Error("Attach blocked dispatch until the deadline")) }, 800)
    })])
    return { ...result, elapsed: performance.now() - start }
  } finally { clearTimeout(timer); controller.abort(); await promise.catch(() => {}) }
}
for (const stream of [false, true]) {
  test("fresh request dispatches even when Attach headers await new input; stream=" + stream, async () => {
    const f = fixture()
    const r = await boundedResponse(parseResponsesRequest({ model, input: "NEW_TASK", stream }), f)
    assert.equal(r.response.status, 200)
    assert.match(r.body, /NEXT_READY/)
    assert.equal(f.calls.filter(c => c.method === RPC_METHODS.ADD_USER_MESSAGE).length, 1)
    assert.equal(f.calls.filter(c => c.method === RPC_METHODS.PREWARM).length, 1)
    assert.equal(f.calls.filter(c => c.method === RPC_METHODS.ATTACH).length, 1)
    console.log("TIMING fresh stream=" + stream + " HTTP=200 AddUserMessage=1 elapsed_ms=" + r.elapsed.toFixed(1))
  })
  test("completed command result precedes buffered Attach headers; stream=" + stream, async () => {
    const f = fixture({ pending: true })
    const text = "Process exited with code 0\nRESULT_FINISHED_718"
    const r = await boundedResponse(parseResponsesRequest({ model, stream, input: [
      { type: "function_call_output", call_id: "call_exec", output: text },
    ] }), f)
    assert.equal(r.response.status, 200)
    assert.match(r.body, /NEXT_READY/)
    const sent = f.calls.filter(c => c.method === RPC_METHODS.RESPOND_SERVER_REQUEST)
    assert.equal(sent.length, 1)
    assert.match(JSON.stringify(sent[0]), /RESULT_FINISHED_718/)
    assert.equal(sent[0].request.requestId, "req_exec")
    assert.equal(sent[0].request.result.dynamicToolCallResponse.success, true)
    assert.equal(f.calls.filter(c => c.method === RPC_METHODS.ADD_USER_MESSAGE || c.method === RPC_METHODS.PREWARM).length, 0)
    assert.equal(f.manager.pendingTurns.size, 0)
    console.log("TIMING tool stream=" + stream + " HTTP=200 RespondServerRequest=1 replay=0 elapsed_ms=" + r.elapsed.toFixed(1))
  })
}
test("Attach failure after tool-result acceptance is not replayed on a fresh thread", async () => {
  const f = fixture({ pending: true, attachFailure: true })
  await assert.rejects(boundedResponse(parseResponsesRequest({ model, input: [
    { type: "function_call_output", call_id: "call_exec", output: "EXEC_FINISHED" },
  ] }), f), /attach denied/)
  assert.equal(f.calls.filter(c => c.method === RPC_METHODS.RESPOND_SERVER_REQUEST).length, 1)
  assert.equal(f.calls.filter(c => c.method === RPC_METHODS.ADD_USER_MESSAGE || c.method === RPC_METHODS.PREWARM).length, 0)
})
test("uncertain tool-result failure aborts Attach without replay or leaked rejection", async () => {
  const f = fixture({ pending: true, deliveryFailure: true })
  await assert.rejects(boundedResponse(parseResponsesRequest({ model, input: [
    { type: "function_call_output", call_id: "call_exec", output: "EXEC_FINISHED" },
  ] }), f), /delivery uncertain/)
  assert.equal(f.calls.filter(c => c.method === RPC_METHODS.RESPOND_SERVER_REQUEST).length, 1)
  assert.ok(f.cancelled())
  assert.equal(f.calls.filter(c => c.method === RPC_METHODS.PREWARM).length, 0)
})
test("command-looking output is not terminal; real turn completion does not wait for EOF", async () => {
  const manager = new AeonChildSessionManager()
  let source, gotOutput
  let cancelled = false
  const observed = new Promise(resolve => { gotOutput = resolve })
  const controller = new AbortController()
  const fetchImpl = async (_url, init) => {
    const { method } = JSON.parse(init.body)
    if (method === RPC_METHODS.PREWARM) return Response.json({ thread: { id: "thread-latency", model } })
    if (method === RPC_METHODS.ADD_USER_MESSAGE) return Response.json({ turn: { id: "turn-latency" } })
    if (method === RPC_METHODS.ATTACH) return new Response(new ReadableStream({
      start(c) {
        source = c
        init.signal.addEventListener("abort", () => { cancelled = true; try { c.close() } catch {} }, { once: true })
        c.enqueue(new TextEncoder().encode(JSON.stringify(frame("itemAgentMessageDelta", {
          threadId: "thread-latency", turnId: "turn-latency", delta: "Process exited with code 0",
        })) + "\n"))
      },
    }), { headers: { "content-type": "application/x-ndjson" } })
    throw new Error("Unexpected " + method)
  }
  let done = false
  const promise = executeProtocolRequest(parseResponsesRequest({ model, input: "run command" }), cred, {
    sessionManager: manager, fetchImpl, warmPool: false, signal: controller.signal,
    onDebugEvent(env) { if (env.result?.notification?.itemAgentMessageDelta) gotOutput() },
  }).then(response => { done = true; return response })
  try {
    await observed
    await new Promise(resolve => setTimeout(resolve, 25))
    assert.equal(done, false, "stdout must not be guessed as completion")
    // Deliberately leave the subscription OPEN after this terminal event.
    source.enqueue(new TextEncoder().encode(JSON.stringify(terminal) + "\n"))
    const timeout = setTimeout(() => controller.abort(), 800)
    try {
      const response = await promise
      assert.equal(response.status, 200)
      await response.text()
      assert.ok(cancelled, "finished turn must abort the still-open subscription")
    } finally { clearTimeout(timeout) }
  } finally { controller.abort(); await promise.catch(() => {}) }
})

for (const pending of [false, true]) {
  test("buffered Attach over real HTTP completes without waiting for EOF; tool=" + pending, { timeout: 5000 }, async () => {
    const manager = new AeonChildSessionManager()
    if (pending) manager.registerPendingToolCalls({
      cred, threadId: "thread-latency", turnId: "turn-latency", model,
      calls: [{ callId: "call_exec", requestId: "req_exec", name: "exec_command" }], answeredRequestIds: new Set(),
    })
    const calls = []
    let subscription, dispatched = false
    const flush = () => {
      if (!subscription || !dispatched) return
      subscription.writeHead(200, { "content-type": "application/x-ndjson" })
      subscription.write([output, terminal].map(x => JSON.stringify(x) + "\n").join(""))
      // Intentionally no end(): completion must not wait for socket EOF.
    }
    const server = createServer(async (req, res) => {
      try {
        const chunks = []
        for await (const c of req) chunks.push(c)
        const { method, request } = JSON.parse(Buffer.concat(chunks).toString())
        calls.push({ method, request })
        if (method === RPC_METHODS.ATTACH) { subscription = res; flush(); return }
        let payload = {}
        if (method === RPC_METHODS.PREWARM) payload = { thread: { id: "thread-latency", model } }
        else if (method === RPC_METHODS.ADD_USER_MESSAGE || method === RPC_METHODS.RESPOND_SERVER_REQUEST) {
          dispatched = true
          if (method === RPC_METHODS.ADD_USER_MESSAGE) payload = { turn: { id: "turn-latency", status: "TURN_STATUS_IN_PROGRESS" } }
        } else { res.writeHead(500); res.end("unexpected method"); return }
        res.writeHead(200, { "content-type": "application/json" })
        res.end(JSON.stringify(payload))
        flush()
      } catch (e) { res.writeHead(500); res.end(e.message) }
    })
    server.listen(0, "127.0.0.1")
    await once(server, "listening")
    try {
      const f = {
        manager,
        fetchImpl: (_url, init) => fetch("http://127.0.0.1:" + server.address().port + "/rpc", init),
      }
      const input = pending
        ? [{ type: "function_call_output", call_id: "call_exec", output: "REAL_HTTP_EXIT_0" }]
        : "NEW_TASK"
      const r = await boundedResponse(parseResponsesRequest({ model, input }), f)
      assert.equal(r.response.status, 200)
      assert.match(r.body, /NEXT_READY/)
      assert.equal(calls.filter(c => c.method === RPC_METHODS.ATTACH).length, 1)
      const sends = calls.filter(c => c.method === (pending ? RPC_METHODS.RESPOND_SERVER_REQUEST : RPC_METHODS.ADD_USER_MESSAGE))
      assert.equal(sends.length, 1)
      if (pending) {
        assert.match(JSON.stringify(sends[0]), /REAL_HTTP_EXIT_0/)
        assert.equal(calls.filter(c => c.method === RPC_METHODS.PREWARM || c.method === RPC_METHODS.ADD_USER_MESSAGE).length, 0)
      }
      console.log("TIMING real_http tool=" + pending + " HTTP=200 dispatched=1 EOF=not-required elapsed_ms=" + r.elapsed.toFixed(1))
    } finally {
      server.closeAllConnections()
      await new Promise(resolve => server.close(resolve))
    }
  })
}
