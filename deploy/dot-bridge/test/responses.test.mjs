// Adapted from chatgpt-dot-bridge's MIT-licensed codex-aeon.test.mjs.
import test from "node:test"
import assert from "node:assert/strict"
import { RPC_METHODS } from "../lib/constants.mjs"
import { AeonChildSessionManager } from "../lib/aeon-client.mjs"
import { parseResponsesRequest, parseChatRequest, parseAnthropicRequest, executeProtocolRequest } from "../lib/translator.mjs"

function makeMockAsbFetch({ replyChunks = ["PO", "NG"], reasoningChunks = ["thinking..."], model = "gpt-6.2-astra" } = {}) {
  const calls = []
  const fetchImpl = async (url, init = {}) => {
    const body = init.body ? JSON.parse(init.body) : {}
    calls.push({ url: String(url), method: body.method, request: body.request, accept: init.headers?.Accept || init.headers?.accept })

    if (body.method === RPC_METHODS.PREWARM) {
      const reqTier = body.request?.serviceTier?.string || null
      const echoedTier = reqTier === "ultrafast" ? { null: {} } : reqTier ? { string: reqTier } : { null: {} }
      return Response.json({
        serviceTier: echoedTier,
        thread: {
          id: `thread-aeon-child-${calls.filter((c) => c.method === RPC_METHODS.PREWARM).length}`,
          threadSource: body.request.threadSource,
          model: body.request.model,
        },
      })
    }

    if (body.method === RPC_METHODS.ATTACH) {
      const enc = new TextEncoder()
      const frames = [
        { result: { notification: { turnStarted: { params: { threadId: body.request.threadId, turn: { id: "turn-1" } } } } } },
        ...reasoningChunks.map((d) => ({
          result: { notification: { itemReasoningSummaryTextDelta: { params: { threadId: body.request.threadId, turnId: "turn-1", itemId: "rs-1", delta: d } } } },
        })),
        ...replyChunks.map((d) => ({
          result: { notification: { itemAgentMessageDelta: { params: { threadId: body.request.threadId, turnId: "turn-1", itemId: "msg-1", delta: d } } } },
        })),
        {
          result: {
            notification: {
              threadTokenUsageUpdated: {
                params: {
                  threadId: body.request.threadId,
                  tokenUsage: { last: { inputTokens: "100", cachedInputTokens: "20", outputTokens: "8", reasoningOutputTokens: "4" } },
                },
              },
            },
          },
        },
        {
          result: {
            notification: {
              turnCompleted: { params: { threadId: body.request.threadId, turn: { id: "turn-1", status: "TURN_STATUS_COMPLETED", durationMs: "320" } } },
            },
          },
        },
      ]
      const stream = new ReadableStream({
        start(ctrl) {
          for (const f of frames) {
            ctrl.enqueue(enc.encode(`${JSON.stringify(f)}\n`))
          }
          ctrl.close()
        },
      })
      return new Response(stream, { status: 200, headers: { "Content-Type": "application/x-ndjson" } })
    }

    if (body.method === RPC_METHODS.ADD_USER_MESSAGE) {
      return Response.json({
        turn: { id: "turn-1", status: "TURN_STATUS_IN_PROGRESS" },
        admissionOutcome: "ADD_USER_MESSAGE_RESPONSE_ADMISSION_OUTCOME_STARTED",
        clientUserMessageId: body.request.clientUserMessageId,
      })
    }

    return Response.json({ ok: true })
  }
  return { fetchImpl, calls }
}


test("executeProtocolRequest streams OpenAI Responses SSE from aeon_child Attach + AddUserMessage with serviceTier", async () => {
  const { fetchImpl, calls } = makeMockAsbFetch()
  const parsed = parseResponsesRequest({
    model: "gpt-6.1-sol",
    reasoning: { effort: "ultra" },
    service_tier: "priority",
    input: "Reply PONG",
    stream: true,
  })

  const res = await executeProtocolRequest(
    parsed,
    { accessToken: "tok", accountId: "acct-1" },
    { fetchImpl, warmPool: false },
  )
  assert.equal(res.status, 200)
  assert.match(res.headers.get("content-type"), /text\/event-stream/)
  const text = await res.text()

  assert.match(text, /event: response\.created/)
  assert.match(text, /event: response\.reasoning_summary_text\.delta/)
  assert.match(text, /event: response\.output_text\.delta/)
  assert.match(text, /"delta":"PO"/)
  assert.match(text, /"delta":"NG"/)
  assert.match(text, /event: response\.completed/)
  assert.match(text, /"output_text":"PONG"/)
  assert.match(text, /"service_tier":"fast"/)

  // Verify RPC order: Prewarm(aeon_child, fast) -> Attach(application/x-ndjson) -> AddUserMessage(gpt-6.1-sol, ultra, fast)
  assert.equal(calls[0].method, RPC_METHODS.PREWARM)
  assert.equal(calls[0].request.threadSource, "aeon_child")
  assert.deepEqual(calls[0].request.serviceTier, { string: "fast" })
  assert.equal(calls[1].method, RPC_METHODS.ATTACH)
  assert.equal(calls[1].accept, "application/x-ndjson")
  assert.equal(calls[2].method, RPC_METHODS.ADD_USER_MESSAGE)
  assert.equal(calls[2].request.model, "gpt-6.1-sol")
  assert.equal(calls[2].request.effort, "max")
  assert.deepEqual(calls[2].request.serviceTier, { string: "fast" })
})

function makeMockToolLoopFetch({ expireRespond = false } = {}) {
  const calls = []
  let attachCount = 0
  let prewarmCount = 0
  const enc = new TextEncoder()

  const fetchImpl = async (url, init = {}) => {
    const body = init.body ? JSON.parse(init.body) : {}
    calls.push({ url: String(url), method: body.method, request: body.request })

    if (body.method === RPC_METHODS.PREWARM) {
      prewarmCount++
      return Response.json({
        serviceTier: body.request?.serviceTier || { null: {} },
        thread: { id: `thread-tool-${prewarmCount}`, model: body.request.model },
      })
    }

    if (body.method === RPC_METHODS.ADD_USER_MESSAGE) {
      return Response.json({
        turn: { id: `turn-${prewarmCount}`, status: "TURN_STATUS_IN_PROGRESS" },
        admissionOutcome: "ADD_USER_MESSAGE_RESPONSE_ADMISSION_OUTCOME_STARTED",
        clientUserMessageId: body.request.clientUserMessageId,
      })
    }

    if (body.method === RPC_METHODS.RESPOND_SERVER_REQUEST) {
      if (expireRespond) {
        return Response.json({ code: 5, message: "thread not found" }, { status: 404 })
      }
      return Response.json({})
    }

    if (body.method === RPC_METHODS.ATTACH) {
      attachCount++
      const tid = body.request.threadId
      if (attachCount === 1) {
        // Turn 1: emit 2 parallel dynamicToolCall serverRequests and keep stream open until client parks/aborts
        const stream = new ReadableStream({
          start(ctrl) {
            const frames = [
              { result: { notification: { turnStarted: { params: { threadId: tid, turn: { id: "turn-1" } } } } } },
              {
                result: {
                  serverRequest: {
                    itemToolCall: {
                      id: { string: "mgr:req:1" },
                      params: { threadId: tid, turnId: "turn-1", callId: "exec-call-1", tool: "write", arguments: { file_path: "a.py", content: "print(1)" } },
                    },
                  },
                },
              },
              {
                result: {
                  serverRequest: {
                    itemToolCall: {
                      id: { string: "mgr:req:2" },
                      params: { threadId: tid, turnId: "turn-1", callId: "exec-call-2", tool: "read", arguments: { file_path: "b.py" } },
                    },
                  },
                },
              },
            ]
            for (const f of frames) ctrl.enqueue(enc.encode(`${JSON.stringify(f)}\n`))
            // Stay open until aborted by settle timer
            init.signal?.addEventListener("abort", () => {
              try { ctrl.error(new DOMException("Aborted", "AbortError")) } catch {}
            })
          },
        })
        return new Response(stream, { status: 200, headers: { "Content-Type": "application/x-ndjson" } })
      }

      // Attach #2 on thread-tool-1: replay answered serverRequest first (must be ignored!), then emit final answer.
      // Attach on fresh fallback thread-tool-2: emit turn-2 final answer directly.
      const isFallbackThread = tid !== "thread-tool-1"
      const activeTurnId = isFallbackThread ? `turn-${prewarmCount}` : "turn-1"
      const frames = [
        ...(!isFallbackThread
          ? [
              {
                result: {
                  serverRequest: {
                    itemToolCall: {
                      id: { string: "mgr:req:1" },
                      params: { threadId: tid, turnId: activeTurnId, callId: "exec-call-1", tool: "write", arguments: { file_path: "a.py", content: "print(1)" } },
                    },
                  },
                },
              },
            ]
          : []),
        { result: { notification: { itemAgentMessageDelta: { params: { threadId: tid, turnId: activeTurnId, itemId: "msg-2", delta: "DONE_WITH_TOOLS" } } } } },
        { result: { notification: { turnCompleted: { params: { threadId: tid, turn: { id: activeTurnId, status: "TURN_STATUS_COMPLETED" } } } } } },
      ]
      const stream = new ReadableStream({
        start(ctrl) {
          for (const f of frames) ctrl.enqueue(enc.encode(`${JSON.stringify(f)}\n`))
          ctrl.close()
        },
      })
      return new Response(stream, { status: 200, headers: { "Content-Type": "application/x-ndjson" } })
    }

    return Response.json({})
  }
  return { fetchImpl, calls }
}

test("Chat Completions, Responses, and Anthropic native dynamicTools + RespondServerRequest loop", async () => {
  const cred = { accessToken: "tok", accountId: "acct-1" }

  // 1. OpenAI Chat Completions streaming parallel tool_calls -> RespondServerRequest continuation
  {
    const { fetchImpl, calls } = makeMockToolLoopFetch()
    const mgr = new AeonChildSessionManager()
    const chatTools = [
      { type: "function", function: { name: "write", description: "write file", parameters: { type: "object", properties: { file_path: { type: "string" } } } } },
      { type: "function", function: { name: "read", description: "read file", parameters: { type: "object", properties: { file_path: { type: "string" } } } } },
    ]

    const req1 = parseChatRequest({
      model: "codex-aeon/gpt-6.1-sol",
      messages: [
        { role: "system", content: "DSH system prompt" },
        { role: "user", content: "Create a.py and read b.py" },
      ],
      tools: chatTools,
      stream: true,
    })
    assert.equal(req1.dynamicTools.length, 2)
    assert.equal(req1.baseInstructions, "DSH system prompt")

    const res1 = await executeProtocolRequest(req1, cred, { fetchImpl, sessionManager: mgr, warmPool: false })
    const sse1 = await res1.text()
    assert.match(sse1, /"id":"exec-call-1"/)
    assert.match(sse1, /"name":"write"/)
    assert.match(sse1, /"id":"exec-call-2"/)
    assert.match(sse1, /"name":"read"/)
    assert.match(sse1, /"finish_reason":"tool_calls"/)

    // Verify Prewarm sends tools and instructions and inherits workspace policy.
    assert.equal(calls[0].method, RPC_METHODS.PREWARM)
    assert.equal(calls[0].request.sandbox, undefined)
    assert.equal(calls[0].request.approvalPolicy, undefined)
    assert.equal(calls[0].request.config.features.flags.apps, false)
    assert.equal(calls[0].request.dynamicTools.values.length, 2)
    assert.equal(calls[0].request.baseInstructions, "DSH system prompt")

    // Step 2: client returns tool outputs -> must hit RespondServerRequest on SAME thread without second Prewarm!
    const req2 = parseChatRequest({
      model: "codex-aeon/gpt-6.1-sol",
      messages: [
        { role: "system", content: "DSH system prompt" },
        { role: "user", content: "Create a.py and read b.py" },
        {
          role: "assistant",
          content: null,
          tool_calls: [
            { id: "exec-call-1", type: "function", function: { name: "write", arguments: '{"file_path":"a.py"}' } },
            { id: "exec-call-2", type: "function", function: { name: "read", arguments: '{"file_path":"b.py"}' } },
          ],
        },
        { role: "tool", tool_call_id: "exec-call-1", content: "Wrote a.py" },
        { role: "tool", tool_call_id: "exec-call-2", content: "b.py contents" },
      ],
      tools: chatTools,
      stream: true,
    })
    assert.equal(req2.toolResults.length, 2)

    const res2 = await executeProtocolRequest(req2, cred, { fetchImpl, sessionManager: mgr, warmPool: false })
    const sse2 = await res2.text()
    assert.match(sse2, /"content":"DONE_WITH_TOOLS"/)
    assert.match(sse2, /"finish_reason":"stop"/)
    // Only 1 Prewarm total across both turns, and 2 RespondServerRequest calls!
    assert.equal(calls.filter((c) => c.method === RPC_METHODS.PREWARM).length, 1)
    const responds = calls.filter((c) => c.method === RPC_METHODS.RESPOND_SERVER_REQUEST)
    assert.equal(responds.length, 2)
    assert.equal(responds[0].request.requestId, "mgr:req:1")
    assert.equal(responds[1].request.requestId, "mgr:req:2")
  }

  // 2. OpenAI Responses function_call -> function_call_output continuation
  {
    const { fetchImpl, calls } = makeMockToolLoopFetch()
    const mgr = new AeonChildSessionManager()
    const req1 = parseResponsesRequest({
      model: "gpt-6.1-sol",
      instructions: "Codex instructions",
      tools: [{ type: "function", name: "write", description: "write", parameters: { type: "object", properties: {} } }],
      input: "Write a.py",
      stream: true,
    })
    const res1 = await executeProtocolRequest(req1, cred, { fetchImpl, sessionManager: mgr, warmPool: false })
    const sse1 = await res1.text()
    assert.match(sse1, /"type":"function_call"/)
    assert.match(sse1, /"call_id":"exec-call-1"/)
    assert.match(sse1, /event: response\.function_call_arguments\.done/)

    const req2 = parseResponsesRequest({
      model: "gpt-6.1-sol",
      instructions: "Codex instructions",
      tools: [{ type: "function", name: "write", description: "write", parameters: { type: "object", properties: {} } }],
      input: [
        { type: "function_call_output", call_id: "exec-call-1", output: "ok" },
        { type: "function_call_output", call_id: "exec-call-2", output: "ok2" },
      ],
      stream: false,
    })
    const res2 = await executeProtocolRequest(req2, cred, { fetchImpl, sessionManager: mgr, warmPool: false })
    const json2 = await res2.json()
    assert.equal(json2.output_text, "DONE_WITH_TOOLS")
    assert.equal(calls.filter((c) => c.method === RPC_METHODS.PREWARM).length, 1)
  }

  // 3. Anthropic Messages tool_use -> tool_result continuation
  {
    const { fetchImpl, calls } = makeMockToolLoopFetch()
    const mgr = new AeonChildSessionManager()
    const req1 = parseAnthropicRequest({
      model: "gpt-6.1-sol",
      system: "Claude Code system",
      tools: [{ name: "write", description: "write", input_schema: { type: "object", properties: {} } }],
      messages: [{ role: "user", content: "Write a.py" }],
      stream: true,
    })
    const res1 = await executeProtocolRequest(req1, cred, { fetchImpl, sessionManager: mgr, warmPool: false })
    const sse1 = await res1.text()
    assert.match(sse1, /"type":"tool_use"/)
    assert.match(sse1, /"id":"exec-call-1"/)
    assert.match(sse1, /"type":"input_json_delta"/)
    assert.match(sse1, /"stop_reason":"tool_use"/)

    const req2 = parseAnthropicRequest({
      model: "gpt-6.1-sol",
      system: "Claude Code system",
      tools: [{ name: "write", description: "write", input_schema: { type: "object", properties: {} } }],
      messages: [
        { role: "user", content: "Write a.py" },
        { role: "assistant", content: [{ type: "tool_use", id: "exec-call-1", name: "write", input: {} }] },
        {
          role: "user",
          content: [
            { type: "tool_result", tool_use_id: "exec-call-1", content: "ok" },
            { type: "tool_result", tool_use_id: "exec-call-2", content: "ok2" },
          ],
        },
      ],
      stream: false,
    })
    const res2 = await executeProtocolRequest(req2, cred, { fetchImpl, sessionManager: mgr, warmPool: false })
    const json2 = await res2.json()
    assert.equal(json2.stop_reason, "end_turn")
    assert.ok(json2.content.some((b) => b.type === "text" && b.text === "DONE_WITH_TOOLS"))
    assert.equal(calls.filter((c) => c.method === RPC_METHODS.PREWARM).length, 1)
  }

  // 4. Expired parked thread gracefully falls back to fresh Prewarm + AddUserMessage
  {
    const { fetchImpl, calls } = makeMockToolLoopFetch({ expireRespond: true })
    const mgr = new AeonChildSessionManager()
    const tools = [{ type: "function", function: { name: "write", description: "write", parameters: { type: "object" } } }]
    const req1 = parseChatRequest({ model: "gpt-6.1-sol", messages: [{ role: "user", content: "go" }], tools, stream: false })
    const res1 = await executeProtocolRequest(req1, cred, { fetchImpl, sessionManager: mgr, warmPool: false })
    const j1 = await res1.json()
    assert.equal(j1.choices[0].finish_reason, "tool_calls")

    const req2 = parseChatRequest({
      model: "gpt-6.1-sol",
      messages: [
        { role: "user", content: "go" },
        { role: "assistant", content: null, tool_calls: [{ id: "exec-call-1", type: "function", function: { name: "write", arguments: "{}" } }] },
        { role: "tool", tool_call_id: "exec-call-1", content: "wrote" },
      ],
      tools,
      stream: false,
    })
    const res2 = await executeProtocolRequest(req2, cred, { fetchImpl, sessionManager: mgr, warmPool: false })
    assert.equal(res2.status, 200)
    const j2 = await res2.json()
    assert.equal(j2.choices[0].message.content, "DONE_WITH_TOOLS")
    assert.equal(calls.filter((c) => c.method === RPC_METHODS.PREWARM).length, 2)
  }

  // 5. Stateless multi-turn Chat Completions reuses warm thread across Turn 1 -> Turn 2 without re-Prewarm
  {
    const { fetchImpl, calls } = makeMockAsbFetch({ replyChunks: ["FIRST_REPLY"] })
    const mgr = new AeonChildSessionManager()
    const tools = [{ type: "function", function: { name: "write", description: "write", parameters: { type: "object" } } }]

    const turn1 = parseChatRequest({
      model: "gpt-6.1-sol",
      messages: [
        { role: "system", content: "sys" },
        { role: "user", content: "Write python 1..100" },
      ],
      tools,
      stream: false,
    })
    const r1 = await executeProtocolRequest(turn1, cred, { fetchImpl, sessionManager: mgr, warmPool: false })
    assert.equal((await r1.json()).choices[0].message.content, "FIRST_REPLY")
    assert.equal(calls.filter((c) => c.method === RPC_METHODS.PREWARM).length, 1)

    const turn2 = parseChatRequest({
      model: "gpt-6.1-sol",
      messages: [
        { role: "system", content: "sys" },
        { role: "user", content: "Write python 1..100" },
        { role: "assistant", content: "FIRST_REPLY" },
        { role: "user", content: "Create the script" },
      ],
      tools,
      stream: false,
    })
    assert.ok(turn2.conversationPrefixHash)
    const r2 = await executeProtocolRequest(turn2, cred, { fetchImpl, sessionManager: mgr, warmPool: false })
    assert.equal(r2.status, 200)
    // Still only 1 Prewarm! Turn 2 sent only "Create the script" via AddUserMessage on the same thread.
    assert.equal(calls.filter((c) => c.method === RPC_METHODS.PREWARM).length, 1)
    const addCalls = calls.filter((c) => c.method === RPC_METHODS.ADD_USER_MESSAGE)
    assert.equal(addCalls.length, 2)
    assert.equal(addCalls[1].request.input.values[0].text.text, "Create the script")
  }
})


test("a delta-only continuation cannot use another gateway session's thread", async () => {
  const sessionManager = new AeonChildSessionManager()
  const owner = { accessToken: "synthetic-token", accountId: "acct-fixture", sessionScope: "73:19" }
  sessionManager.saveChain("resp_private", "thread_private", "gpt-6.1-sol", owner)
  const parsed = parseResponsesRequest({ model: "gpt-6.1-sol", previous_response_id: "resp_private", input: "next" })
  const response = await executeProtocolRequest(parsed, { ...owner, sessionScope: "73:29" }, {
    sessionManager,
    warmPool: false,
    fetchImpl: () => assert.fail("a foreign continuation must not reach Dot"),
  })
  assert.equal(response.status, 400)
  assert.equal((await response.json()).error.code, "previous_response_not_found")
  assert.equal(sessionManager.getChain("resp_private", owner).threadId, "thread_private")
})

test("a workspace 403 stops the request without another Prewarm", async () => {
  const methods = []
  const fetchImpl = async (url, init) => {
    methods.push(JSON.parse(init.body).method)
    return Response.json({ code: 7, message: "permission denied" }, { status: 403 })
  }
  await assert.rejects(executeProtocolRequest(parseResponsesRequest({ model: "gpt-6.1-sol", input: "hello" }),
    { accessToken: "synthetic-token" }, { fetchImpl, warmPool: false, sessionManager: new AeonChildSessionManager() }), { httpStatus: 403 })
  assert.deepEqual(methods, [RPC_METHODS.PREWARM])
})
