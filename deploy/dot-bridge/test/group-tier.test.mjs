import test from "node:test"
import assert from "node:assert/strict"
import { readFile } from "node:fs/promises"
import { dirname, resolve, join } from "node:path"
import { pathToFileURL, fileURLToPath } from "node:url"
import { EventEmitter } from "node:events"
import { Readable, Writable } from "node:stream"
import { pipeline } from "node:stream/promises"
import { runInNewContext } from "node:vm"

// Exercise the real worker handler and translator; only local socket lifetime
// and upstream transport are stubbed. Canonical service_tier comes from Go's
// group/global policy, not a fresh decision in the Node worker.
export async function probe(serverPath, body, env = {}) {
  const root = dirname(serverPath)
  const constants = await import(pathToFileURL(join(root, "lib/constants.mjs")))
  const aeon = await import(pathToFileURL(join(root, "lib/aeon-client.mjs")))
  const translator = await import(pathToFileURL(join(root, "lib/translator.mjs")))
  const compact = await import(pathToFileURL(join(root, "lib/compact.mjs")))
  const { RPC_METHODS } = constants
  const calls = []
  const upstreamFetch = async (_url, init) => {
    const { method, request } = JSON.parse(init.body)
    calls.push({ method, request })
    let payload
    if (method === RPC_METHODS.PREWARM) {
      payload = { thread: { id: "thread-policy", model: request.model }, serviceTier: request.serviceTier || { null: {} } }
    } else if (method === RPC_METHODS.ADD_USER_MESSAGE) {
      payload = { turn: { id: "turn-policy", status: "TURN_STATUS_IN_PROGRESS" }, admissionOutcome: "ADD_USER_MESSAGE_RESPONSE_ADMISSION_OUTCOME_STARTED" }
    } else if (method === RPC_METHODS.ATTACH) {
      const frame = (name, params) => ({ result: { notification: { [name]: { params } } } })
      const frames = [
        frame("turnStarted", { threadId: "thread-policy", turn: { id: "turn-policy" } }),
        frame("itemAgentMessageDelta", { threadId: "thread-policy", turnId: "turn-policy", itemId: "msg-policy", delta: "POLICY_OK" }),
        frame("turnCompleted", { threadId: "thread-policy", turn: { id: "turn-policy", status: "TURN_STATUS_COMPLETED" } }),
      ]
      return { status: 200, statusText: "OK", headers: { "content-type": "application/x-ndjson" }, body: Readable.from(frames.map(f => Buffer.from(JSON.stringify(f) + "\n"))) }
    } else {
      throw new Error("Unexpected RPC: " + method)
    }
    return { status: 200, statusText: "OK", headers: { "content-type": "application/json" }, body: Readable.from([Buffer.from(JSON.stringify(payload))]) }
  }
  let handler
  runInNewContext((await readFile(serverPath, "utf8")).replace(/^import .+$/gm, ""), {
    ...constants, ...aeon, ...translator, ...compact,
    createServer: fn => { handler = fn; return { listen() {} } },
    Readable, pipeline, fetch: upstreamFetch,
    HttpsProxyAgent: class { constructor() { throw new Error("Unexpected proxy") } },
    SocksProxyAgent: class { constructor() { throw new Error("Unexpected proxy") } },
    process: { env, stdin: { once() {}, resume() {} }, exit() { throw new Error("Unexpected exit") } },
    Buffer, URL, AbortController, Response, console,
  }, { filename: serverPath })
  const req = new EventEmitter()
  Object.assign(req, { method: "POST", url: "/internal/v1/responses", headers: {
    "x-sub2api-upstream-token": "synthetic-token",
    "x-sub2api-session-scope": "group-tier-regression",
  } })
  const chunks = []
  const res = new Writable({ write(chunk, _encoding, callback) { chunks.push(Buffer.from(chunk)); callback() } })
  res.setHeader = () => {}
  res.writeHead = status => { res.statusCode = status }
  const pending = handler(req, res)
  req.emit("data", Buffer.from(JSON.stringify(body)))
  req.emit("end")
  await pending
  const text = Buffer.concat(chunks).toString("utf8")
  const prewarm = calls.find(c => c.method === RPC_METHODS.PREWARM)?.request
  const message = calls.find(c => c.method === RPC_METHODS.ADD_USER_MESSAGE)?.request
  return { status: res.statusCode, prewarmTier: prewarm?.serviceTier?.string ?? null, messageTier: message?.serviceTier?.string ?? null, messageEffort: message?.effort ?? null, output: text }
}

const cases = [
  ["group Fast vs env Ultra Fast", { service_tier: "priority", reasoning: { effort: "low" } }, "ultrafast", "fast", "low"],
  ["group Ultra Fast vs env Fast", { service_tier: "ultrafast", reasoning: { effort: "high" } }, "fast", "ultrafast", "high"],
  ["group Fast beats stale speed aliases", { service_tier: "priority", speed: "ultrafast", serviceTier: "ultrafast", reasoning_effort: "medium" }, "ultrafast", "fast", "medium"],
  ["group Ultra Fast beats stale speed aliases", { service_tier: "ultrafast", speed: "fast", serviceTier: "fast", effort: "xhigh" }, "fast", "ultrafast", "xhigh"],
  ["policy removed tier does not resurrect env or aliases", { speed: "ultrafast", serviceTier: "ultrafast", reasoning: { effort: "low" } }, "ultrafast", null, "low"],
  ["explicit standard beats stale speed", { service_tier: "default", speed: "fast", reasoning: { effort: "medium" } }, "ultrafast", null, "medium"],
  ["null tier remains standard", { service_tier: null, speed: "ultrafast", effort: "high" }, "ultrafast", null, "high"],
  ["missing tier remains standard", { reasoning: { effort: "xhigh" } }, "ultrafast", null, "xhigh"],
  ["Fast accepts max", { service_tier: "priority", reasoning: { effort: "max" } }, "ultrafast", "fast", "max"],
  ["Ultra Fast preserves ultra alias normalization", { service_tier: "ultrafast", reasoning: { effort: "ultra" } }, "fast", "ultrafast", "max"],
  ["missing effort keeps existing max fallback", { service_tier: "priority" }, "ultrafast", "fast", "max"],
]
const target = process.argv.includes("--probe")
  ? process.argv[process.argv.indexOf("--probe") + 1]
  : resolve(dirname(fileURLToPath(import.meta.url)), "../server.mjs")
if (process.argv.includes("--probe")) {
  for (const [label, fields, tier] of cases) {
    const result = await probe(target, { model: "gpt-6.1-sol", input: "Reply POLICY_OK", ...fields, stream: false }, { DOT_BRIDGE_DEFAULT_SERVICE_TIER: tier, DOT_BRIDGE_DEFAULT_EFFORT: "max" })
    assert.equal(result.status, 200)
    assert.ok(result.output.includes("POLICY_OK"))
    const { output, ...observed } = result
    console.log(JSON.stringify({ label, ...observed }))
  }
} else {
  test("Dot worker preserves gateway group tier and downstream reasoning effort", { timeout: 15000 }, async t => {
    for (const [label, fields, tier, expectedTier, effort] of cases) {
      for (const stream of [false, true]) {
        await t.test(label + " stream=" + stream, async () => {
          const body = { model: "gpt-6.1-sol", input: "Reply POLICY_OK", ...fields, stream }
          const original = JSON.stringify(body)
          const result = await probe(target, body, { DOT_BRIDGE_DEFAULT_SERVICE_TIER: tier, DOT_BRIDGE_DEFAULT_EFFORT: "max" })
          assert.equal(result.status, 200)
          assert.equal(result.prewarmTier, expectedTier)
          assert.equal(result.messageTier, expectedTier)
          assert.equal(result.messageEffort, effort)
          assert.ok(result.output.includes("POLICY_OK"))
          assert.equal(JSON.stringify(body), original)
        })
      }
    }
  })
}