import test from "node:test"
import assert from "node:assert/strict"
import { fileURLToPath } from "node:url"
import { probe } from "./helpers/worker-probe.mjs"
import { RPC_METHODS } from "../lib/constants.mjs"
import { encodeDotSummary } from "../lib/compact-codec.mjs"
const server = fileURLToPath(new URL("../server.mjs", import.meta.url))
const model = "gpt-6.1-terra"
const fact = "SUMMARY_FACT_2600: preserve the blue widget."
const old = { type: "compaction", id: "cmp_fixture_2600", status: "in_progress", encrypted_content: "" }
const completed = { type: "compaction", id: old.id, status: "completed", summary: [{ type: "summary_text", text: fact }] }
const tools = [
 { type: "function_call", call_id: "call_2600", name: "read", arguments: "{}" },
 { type: "function_call_output", call_id: "call_2600", output: "RESULT_2600" },
 { role: "user", content: "NEXT_2600" },
]
const cases = [
 ["completed-summary-only", [old, completed]],
 ["summary-only-before-empty", [completed, old]],
 ["completed-content-only", [old, { ...completed, summary: undefined, content: [{ type: "output_text", text: fact }] }]],
 ["nested-placeholder", [{ role: "assistant", content: [old] }, completed]],
]
for (const [name, input] of cases) {
 test("same-request completed readable projection repairs " + name, async () => {
  for (const [path, stream] of [["/internal/v1/responses", false], ["/internal/v1/responses", true], ["/internal/v1/responses/compact", false]]) {
   const r = await probe(server, { model, input: [...input, ...tools], stream }, {}, { path, replyText: "SUMMARY_DONE_2600" })
   assert.equal(r.status, 200, name + ": " + r.output)
   const sent = JSON.stringify(r.calls.find(c => c.method === RPC_METHODS.ADD_USER_MESSAGE).request)
   for (const marker of [fact, "call_2600", "RESULT_2600", "NEXT_2600"]) assert.ok(sent.includes(marker), marker)
   assert.equal(r.calls.filter(c => c.method === RPC_METHODS.ADD_USER_MESSAGE).length, 1)
  }
 })
}
test("unknown provider blob is diagnosed at its actual input position without content leakage", async () => {
 for (const nested of [false, true]) {
  const bad = { type: "compaction", id: "private-item-id-2600", encrypted_content: "private-opaque-state-2600" }
  const item = nested ? { role: "assistant", content: [{ type: "output_text", text: "VISIBLE_CONTEXT" }, bad] } : bad
  const r = await probe(server, { model, stream: true, input: [{ type: "reasoning", encrypted_content: "PRIVATE_HISTORY_2600" }, nested ? { role: "assistant", content: [{ type: "output_text", text: "" }, bad] } : bad] })
  assert.equal(r.status, 400)
  assert.equal(r.calls.length, 0)
  const error = JSON.parse(r.output).error
  assert.equal(error.param, nested ? "input[1].content[1]" : "input[1]")
  assert.match(error.message, /wire=unrecognized; summary=absent; content=absent; text=absent; copy=incomplete/)
  for (const secret of ["private-item-id-2600", "private-opaque-state-2600", "PRIVATE_HISTORY_2600"]) assert.ok(!r.output.includes(secret))
 }
})
test("unrecoverable copies do not block supplied readable input or pretend to decrypt", async () => {
 const opaque = { ...old, status: "completed", encrypted_content: "private-opaque-state-2600" }
 for (const input of [
  [opaque, completed],
  [old, { ...completed, status: "in_progress" }],
  [old, { ...completed, id: "other-id" }],
  [old, completed, { ...completed, summary: "OTHER_FACT" }],
  [old, { ...completed, encrypted_content: "wire-A" }, { ...completed, encrypted_content: "wire-B" }],
 ]) {
  const r = await probe(server, { model, input: [...input, ...tools] })
  assert.equal(r.status, 200)
  const sent = JSON.stringify(r.calls.find(c => c.method === RPC_METHODS.ADD_USER_MESSAGE).request)
  for (const marker of ["NEXT_2600", "RESULT_2600", "call_2600"]) assert.ok(sent.includes(marker))
  for (const hidden of ["private-opaque-state-2600", "wire-A", "wire-B", "Earlier compacted history is unavailable"]) assert.ok(!sent.includes(hidden))
 }
})
test("valid tagged Dot summary alone is readable on the screenshot model", async () => {
 const r = await probe(server, { model, stream: true, input: [{ type: "compaction", encrypted_content: encodeDotSummary(fact) }, ...tools] })
 assert.equal(r.status, 200)
 assert.ok(JSON.stringify(r.calls.find(c => c.method === RPC_METHODS.ADD_USER_MESSAGE)).includes(fact))
})
test("malformed recognized carrier has safe specific diagnostics, never generic missing-summary fallback", async () => {
 const r = await probe(server, { model, input: [{ type: "compaction", encrypted_content: "dot-summary-v1:!", summary: "must not hide corrupt data" }, ...tools] })
 assert.equal(r.status, 400)
 assert.equal(r.calls.length, 0)
 const error = JSON.parse(r.output).error
 assert.equal(error.param, "input[0]")
 assert.match(error.message, /Invalid Dot compaction payload/)
 assert.match(error.message, /wire=dot_v1; summary=present/)
 assert.ok(!r.output.includes("must not hide corrupt data"))
})
