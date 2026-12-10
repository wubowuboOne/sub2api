import test from "node:test"
import assert from "node:assert/strict"
import { fileURLToPath } from "node:url"
import { probe } from "./helpers/worker-probe.mjs"
import { readCompactionSummary, encodeDotSummary } from "../lib/compact-codec.mjs"
import { parseResponsesRequest } from "../lib/translator.mjs"
import { RPC_METHODS } from "../lib/constants.mjs"

const server = fileURLToPath(new URL("../server.mjs", import.meta.url))
const path = "/internal/v1/responses/compact"
const history = [
  { role: "user", content: "Remember EARLY_ALPHA and edit note.txt next." },
  { role: "assistant", content: "Will edit note.txt." },
  { type: "function_call", call_id: "old-call", name: "write", arguments: '{"path":"note.txt"}' },
  { type: "function_call_output", call_id: "old-call", output: "File did not exist" },
]
const summary = "EARLY_ALPHA. Pending: edit note.txt. old-call result: File did not exist."
const body = { model: "gpt-6.1-sol", input: history, instructions: "Keep all key facts", reasoning: { effort: "low" }, service_tier: "priority" }

test("explicit compact uses same model, group speed and client effort; replay survives restart", async () => {
  const result = await probe(server, { ...body, stream: true, tools: [{ type: "function", name: "dangerous_write", parameters: {} }], tool_choice: "required" },
    { DOT_BRIDGE_DEFAULT_SERVICE_TIER: "ultrafast", DOT_BRIDGE_DEFAULT_EFFORT: "max" }, { path, replyText: summary })
  assert.equal(result.status, 200)
  const compact = JSON.parse(result.output)
  assert.equal(compact.object, "response.compaction")
  assert.equal(compact.output.length, 1)
  assert.equal(compact.output[0].type, "compaction")
  assert.match(compact.output[0].encrypted_content, /^dot-summary-v1:/)
  assert.equal(readCompactionSummary(compact.output[0]), summary)
  assert.equal(result.prewarmTier, "fast")
  assert.equal(result.messageTier, "fast")
  assert.equal(result.messageEffort, "low")
  const warm = result.calls.find(c => c.method === RPC_METHODS.PREWARM).request
  assert.equal(warm.model, body.model)
  assert.equal(warm.dynamicTools, undefined)
  const message = result.calls.find(c => c.method === RPC_METHODS.ADD_USER_MESSAGE).request
  const sent = JSON.stringify(message)
  for (const marker of ["EARLY_ALPHA", "old-call", "File did not exist", "Keep all key facts"]) assert.ok(sent.includes(marker), marker)
  assert.ok(!sent.includes("dangerous_write"))
  const replayItem = JSON.parse(JSON.stringify(compact.output[0]))
  // A new handler and new session manager: no dependency on live chain or cache.
  const next = await probe(server, { model: body.model, input: [replayItem, { role: "user", content: "Continue" }] })
  assert.equal(next.status, 200)
  const replaySent = JSON.stringify(next.calls.find(c => c.method === RPC_METHODS.ADD_USER_MESSAGE).request)
  assert.ok(replaySent.includes("EARLY_ALPHA"))
  assert.ok(replaySent.includes("Continue"))
  assert.ok(!replaySent.includes(replayItem.encrypted_content))
})

test("native v2 trigger emits one compact item in JSON and valid SSE lifecycle", async () => {
  for (const stream of [false, true]) {
    const result = await probe(server, { ...body, service_tier: "ultrafast", stream, input: [...history, { type: "compaction_trigger" }] }, {}, { replyText: summary })
    assert.equal(result.status, 200)
    assert.equal(result.prewarmTier, "ultrafast")
    assert.equal(result.messageEffort, "low")
    const events = stream ? result.output.trimEnd().split("\n\n").map(frame => {
      const [header, data] = frame.split("\n")
      const event = JSON.parse(data.slice("data: ".length))
      assert.equal(header, "event: " + event.type)
      return event
    }) : []
    const completed = stream ? events.at(-1).response : JSON.parse(result.output)
    assert.equal(completed.object, "response")
    assert.equal(completed.status, "completed")
    assert.equal(completed.output.length, 1)
    assert.equal(readCompactionSummary(completed.output[0]), summary)
    if (!stream) continue

    assert.deepEqual(events.map(e => e.type), [
      "response.created", "response.in_progress", "response.output_item.added", "response.output_item.done", "response.completed",
    ])
    assert.deepEqual(events.map(e => e.sequence_number), [0, 1, 2, 3, 4])
    for (const e of events.slice(0, 2)) {
      assert.equal(e.response.id, completed.id)
      assert.equal(e.response.status, "in_progress")
      assert.deepEqual(e.response.output, [])
    }
    const [, , added, done] = events
    assert.equal(added.output_index, 0)
    assert.equal(done.output_index, 0)
    assert.equal(done.item.status, "completed")
    assert.deepEqual(done.item, completed.output[0])
    assert.deepEqual(added.item, { ...done.item, status: "in_progress" })
    // A consumer may retain the first announced item and only the portable wire fields.
    const { id, type, encrypted_content } = added.item
    const replay = await probe(server, { model: body.model, stream: true, input: [
      { id, type, encrypted_content }, { role: "user", content: "REPLAY_NEXT" },
    ] })
    assert.equal(replay.status, 200)
    const sent = JSON.stringify(replay.calls.find(c => c.method === RPC_METHODS.ADD_USER_MESSAGE).request)
    assert.ok(sent.includes(summary) && sent.includes("REPLAY_NEXT"))
    assert.ok(!sent.includes(encrypted_content))
    assert.match(replay.output, /"type":"message"/)
    assert.doesNotMatch(replay.output, /"type":"compaction"/)
  }
})

test("recompaction decodes prior opaque summary instead of forgetting it", async () => {
  const result = await probe(server, { ...body, input: [{ type: "compaction", encrypted_content: encodeDotSummary("PRIOR_MARKER important") }, ...history] }, {}, { path, replyText: summary })
  assert.equal(result.status, 200)
  const sent = JSON.stringify(result.calls.find(c => c.method === RPC_METHODS.ADD_USER_MESSAGE).request)
  assert.ok(sent.includes("PRIOR_MARKER important"))
})

test("visible compaction history survives both ordinary replay and explicit recompaction", async () => {
  const visible = [{ type: "summary_text", text: "VISIBLE_CONTEXT" }]
  const opaque = "opaque-other-provider"
  for (const item of [
    { type: "compaction", summary: [], content: visible, encrypted_content: opaque },
    { type: "compaction_summary", summary: [{ text: {} }], content: "", text: "VISIBLE_CONTEXT", encrypted_content: opaque },
    { role: "assistant", content: [{ type: "compaction_summary", summary: visible, encrypted_content: opaque }] },
  ]) {
    for (const compact of [false, true]) {
      const input = [item, { role: "user", content: "NEXT_MESSAGE" }]
      const r = await probe(server, { model: body.model, input }, {}, { path: compact ? path : "/internal/v1/responses", replyText: summary })
      assert.equal(r.status, 200)
      assert.equal(JSON.parse(r.output).output[0].type, compact ? "compaction" : "message")
      const sent = JSON.stringify(r.calls.find(c => c.method === RPC_METHODS.ADD_USER_MESSAGE).request)
      assert.ok(sent.includes("VISIBLE_CONTEXT") && sent.includes("NEXT_MESSAGE"))
      assert.ok(!sent.includes(opaque) && !sent.includes("[object Object]"))
    }
  }
})

test("empty, foreign-only, malformed and oversized summaries are rejected before a Dot RPC", async () => {
  for (const item of [
    { type: "compaction", id: "cmp_empty", encrypted_content: "" },
    { type: "compaction_summary", encrypted_content: "opaque-other-provider" },
    { type: "compaction", summary: [{ text: {} }] },
    { type: "compaction", encrypted_content: "dot-summary-v1:!", summary: "must not hide a corrupt Dot item" },
    { type: "compaction_summary", content: [{ text: "é".repeat(65536) }, { text: "é".repeat(65536) }] },
  ]) {
    for (const suffix of ["", "/compact"]) {
      const r = await probe(server, { model: body.model, input: [item, ...history] }, {}, { path: "/internal/v1/responses" + suffix })
      assert.equal(r.status, 400)
      assert.equal(r.calls.length, 0)
    }
  }
})

test("invalid or oversized history and foreign/malformed compaction fail before upstream", async () => {
  for (const fields of [
    { model: "" }, { model: "gpt-image-2" }, { input: [] }, { input: "" }, { input: null }, { input: [null] }, { input: [7] },
    { previous_response_id: "resp_foreign" },
    { input: [{ type: "compaction", encrypted_content: "gAAAA-foreign" }] },
    { input: [{ type: "compaction", encrypted_content: "dot-summary-v1:!" }] },
    { input: [{ type: "compaction_trigger" }] },
    { input: "X".repeat(500001) },
  ]) {
    const result = await probe(server, { ...body, ...fields }, {}, { path })
    assert.ok([400, 413].includes(result.status), JSON.stringify(fields).slice(0, 100) + " status=" + result.status)
    assert.equal(result.calls.length, 0)
  }
})

test("upstream failure and empty summary do not produce success compaction", async () => {
  const failed = await probe(server, body, {}, { path, status: 429 })
  assert.equal(failed.status, 429)
  assert.equal(JSON.parse(failed.output).output, undefined)
  const empty = await probe(server, body, {}, { path, replyText: "" })
  assert.equal(empty.status, 502)
  assert.equal(JSON.parse(empty.output).error.code, "compaction_failed")
})

test("codec rejects malformed tokens; visible foreign summaries are still readable", () => {
  assert.throws(() => encodeDotSummary(""), /empty/)
  for (const text of ["!", "YWJj=", "_w", "A"]) assert.throws(() => readCompactionSummary({ encrypted_content: "dot-summary-v1:" + text }), /Invalid/)
  assert.equal(readCompactionSummary({ summary: [{ type: "summary_text", text: "visible marker" }] }), "visible marker")
  assert.throws(() => parseResponsesRequest({ model: body.model, input: [{ type: "compaction", encrypted_content: "foreign" }] }), /no readable/)
  const original = JSON.stringify(body)
  parseResponsesRequest(body)
  assert.equal(JSON.stringify(body), original)
})