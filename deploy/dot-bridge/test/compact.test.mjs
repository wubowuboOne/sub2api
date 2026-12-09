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
    const completed = stream
      ? result.output.split("\n\n").map(chunk => chunk.split("\n").find(l => l.startsWith("data: "))).filter(Boolean).map(l => JSON.parse(l.slice(6))).find(e => e.type === "response.completed").response
      : JSON.parse(result.output)
    assert.equal(completed.object, "response")
    assert.equal(readCompactionSummary(completed.output[0]), summary)
    if (stream) assert.ok(result.output.includes("event: response.output_item.done"))
  }
})

test("recompaction decodes prior opaque summary instead of forgetting it", async () => {
  const result = await probe(server, { ...body, input: [{ type: "compaction", encrypted_content: encodeDotSummary("PRIOR_MARKER important") }, ...history] }, {}, { path, replyText: summary })
  assert.equal(result.status, 200)
  const sent = JSON.stringify(result.calls.find(c => c.method === RPC_METHODS.ADD_USER_MESSAGE).request)
  assert.ok(sent.includes("PRIOR_MARKER important"))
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