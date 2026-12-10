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

test("empty/foreign-only without other history, malformed and oversized summaries are rejected", async () => {
  for (const item of [
    { type: "compaction", id: "cmp_empty", encrypted_content: "" },
    { type: "compaction_summary", encrypted_content: "opaque-other-provider" },
    { type: "compaction", summary: [{ text: {} }] },
    { type: "compaction", encrypted_content: "dot-summary-v1:!", summary: "must not hide a corrupt Dot item" },
    { type: "compaction_summary", content: [{ text: "é".repeat(65536) }, { text: "é".repeat(65536) }] },
  ]) {
    for (const suffix of ["", "/compact"]) {
      const r = await probe(server, { model: body.model, input: [item] }, {}, { path: "/internal/v1/responses" + suffix })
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
test("Sub2API projected compact items carry visible context, never provider ciphertext", async () => {
  const observed = "项目代号: 青松\nuse call_11"
  const head = Buffer.from(observed, "utf8").toString("base64url")
  for (const state of ["", "opaque.xai.part.two"]) {
    const item = { type: "compaction", encrypted_content: "sub2api-compact-v1:" + head + "." + state }
    for (const useCompact of [false, true]) {
      const r = await probe(server, { model: body.model, input: [item, { role: "user", content: "NEXT_893" }] }, {},
        { path: useCompact ? path : "/internal/v1/responses", replyText: summary })
      assert.equal(r.status, 200)
      const sent = JSON.stringify(r.calls.find(c => c.method === RPC_METHODS.ADD_USER_MESSAGE).request)
      assert.ok(sent.includes("项目代号: 青松") && sent.includes("call_11") && sent.includes("NEXT_893"))
      assert.ok(!sent.includes("sub2api-compact-v1:") && !sent.includes("opaque.xai"))
    }
  }
  // Fail closed even if a damaged, recognized carrier has a plausible fallback.
  for (const raw of [head, "_w.", "YR.", "YQ==.", head + "." + "s".repeat(1024 * 1024 + 1)]) {
    assert.throws(() => readCompactionSummary({ encrypted_content: "sub2api-compact-v1:" + raw, summary: "not a repair" }), /Invalid Sub2API/)
  }
})

test("framing whitespace is harmless, and distinct readable parts all survive", () => {
  const payload = encodeDotSummary("fact A")
  assert.equal(readCompactionSummary({ encrypted_content: " \t" + payload + "\r\n", summary: [{ text: "fact A" }],
    content: [{ type: "output_text", text: "fact B" }, { type: "output_text", text: "fact B" }], text: "fact C" }),
    "fact A\nfact B\nfact B\nfact C")
  assert.throws(() => readCompactionSummary({ encrypted_content: "  dot-summary-v1:!" }), /Invalid Dot/)
  assert.throws(() => readCompactionSummary({ summary: "a".repeat(145000), content: "b".repeat(145000) }), /256 KiB/)
  assert.throws(() => readCompactionSummary({ encrypted_content: "gAAAA-not-a-Dot-token" }), /no readable/)
})

test("new readable carriers do not turn unknown parts into text or elevate roles", () => {
  const item = { type:"compaction", encrypted_content:encodeDotSummary("history only"), content:[{type:"encrypted_content",text:"not visible"}] }
  assert.equal(readCompactionSummary(item), "history only")
  for (const role of ["system","developer"]) {
    assert.throws(() => parseResponsesRequest({model:body.model,input:[{role,content:[item]}]}), /conversation history/)
  }
})

test("a projected legacy checkpoint can use only the exact readable copy in this request", async () => {
  const raw = "opaque-from-issuer.do-not-forward"
  const lost = { type: "compaction", encrypted_content: raw }
  const fact = "Prior decision: keep the blue widget."
  const final = { type: "compaction_summary", id: "cmp_A", status: "completed", encrypted_content: raw, summary: [{ type: "summary_text", text: fact }] }
  const carrier = { type: "compaction", encrypted_content: "sub2api-compact-v1:" + Buffer.from(fact).toString("base64url") + "." + raw }
  const pending = { type: "compaction", id: "cmp_A", encrypted_content: "", status: "in_progress" }
  const tool = { type: "function_call_output", call_id: "call_existing", output: "tool-result-441" }
  const ask = { role: "user", content: "next-question-173" }
  for (const pair of [[lost, final], [final, lost], [lost, carrier], [pending, final],
    [{ role: "assistant", content: [lost] }, final]]) {
    for (const url of ["/internal/v1/responses", path]) {
      const r = await probe(server, { model: body.model, input: [...pair, tool, ask] }, {}, { path: url, replyText: summary })
      assert.equal(r.status, 200)
      const sent = JSON.stringify(r.calls.find(c => c.method === RPC_METHODS.ADD_USER_MESSAGE).request)
      for (const s of [fact, "call_existing", tool.output, ask.content]) assert.ok(sent.includes(s), s)
      assert.ok(!sent.includes(raw) && !sent.includes("sub2api-compact-v1:"))
    }
  }
  const alien = { ...final, encrypted_content: "unrelated-blob" }
  for (const items of [
    [lost], [lost, alien], [pending, final, alien],
    [{ ...lost, id: "cmp_different" }, final],
    [lost, final, { ...final, summary: "different readable history" }],
    [lost, { ...final, status: "in_progress" }, ask],
    [lost, { type: "compaction", encrypted_content: encodeDotSummary(fact) }],
    [{ ...lost, encrypted_content: "dot-summary-v1:!" }, final],
  ]) {
    const r = await probe(server, { model: body.model, input: [...items, ask] })
    const malformed = items.some(it => it.encrypted_content === "dot-summary-v1:!")
    assert.equal(r.status, malformed ? 400 : 200)
    if (malformed) assert.equal(r.calls.length, 0)
    else {
      const sent = JSON.stringify(r.calls.find(c => c.method === RPC_METHODS.ADD_USER_MESSAGE).request)
      assert.ok(sent.includes(ask.content))
      assert.ok(!sent.includes(raw) && !sent.includes("unrelated-blob"))
      assert.ok(!sent.includes("Earlier compacted history is unavailable"))
    }
  }
})

test("a new Dot checkpoint is replayable if the client keeps just the readable field", async () => {
  const issued = await probe(server, body, {}, { path, replyText: summary })
  const { type, summary: readable } = JSON.parse(issued.output).output[0]
  assert.deepEqual(readable, [{ type: "summary_text", text: summary }])
  const r = await probe(server, { model: body.model, input: [{ type, summary: readable }, { role: "user", content: "final-marker-812" }] })
  assert.equal(r.status, 200)
  const sent = JSON.stringify(r.calls.find(c => c.method === RPC_METHODS.ADD_USER_MESSAGE).request)
  for (const marker of ["EARLY_ALPHA", "old-call", "File did not exist", "final-marker-812"]) assert.ok(sent.includes(marker))
})

test("projected legacy DeepSeek with its documented text envelope needs no other copy", async () => {
  const text = "\n**1. Primary Request and Intent:** remember 原始代号-476.\n2. Key Technical Concepts: preserve result KEY_DETAIL_91.\n"
  const legacy = { type: "compaction", encrypted_content: " \n<summary>" + text + "</summary>\r\n" }
  for (const suffix of ["", "/compact"]) {
    const r = await probe(server, { model: body.model, input: [legacy, { role:"user", content:"next-message-829" }] }, {},
      { path: "/internal/v1/responses" + suffix, replyText: summary })
    assert.equal(r.status, 200)
    const sent = JSON.stringify(r.calls.find(c => c.method === RPC_METHODS.ADD_USER_MESSAGE).request)
    for (const s of ["原始代号-476","KEY_DETAIL_91","next-message-829"]) assert.ok(sent.includes(s))
    assert.ok(!sent.includes("<summary>"))
  }
  for (const raw of [
    "<summary>gAAAA-unreadable</summary>", "<summary>" + text, "<summary>" + text + "</summary> unrelated suffix",
    Buffer.from(text).toString("base64url"), "This looks like English but has no format marker",
    "ordinary token with <summary>" + text + "</summary>",
  ]) assert.throws(() => readCompactionSummary({ encrypted_content:raw }), /no readable/)
})
