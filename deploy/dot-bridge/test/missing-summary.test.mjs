import test from "node:test"
import assert from "node:assert/strict"
import { fileURLToPath } from "node:url"
import { probe } from "./helpers/worker-probe.mjs"
import { RPC_METHODS } from "../lib/constants.mjs"
import { encodeDotSummary, restoreDotCompactionInput } from "../lib/compact-codec.mjs"
import { parseResponsesRequest, executeProtocolRequest } from "../lib/translator.mjs"
import { AeonChildSessionManager } from "../lib/aeon-client.mjs"

const server = fileURLToPath(new URL("../server.mjs", import.meta.url))
const model = "gpt-6.1-terra"
const gap = "Earlier compacted history is unavailable"
const tool = [
 { type: "function_call", call_id: "call_keep_41", name: "read", arguments: '{"path":"kept.txt"}' },
 { type: "function_call_output", call_id: "call_keep_41", output: "tool-result: 9917" },
 { role: "user", content: "WIRE_NEXT_443" },
]
const missing = [
 { type: "compaction", encrypted_content: "private-opaque-xai-state", id: "private-id" },
 { type: "compaction_summary", encrypted_content: "gAAAA-foreign-value" },
 { type: "compaction", encrypted_content: "" },
 { type: "compaction_summary" },
]
for (const [index, item] of missing.entries()) {
 test("missing checkpoint continues from available content variant=" + index, async () => {
  for (const [path, stream, trigger] of [
   ["/internal/v1/responses", false, false],
   ["/internal/v1/responses", true, false],
   ["/internal/v1/responses/compact", false, false],
   ["/internal/v1/responses", true, true],
  ]) {
   // Match reported position input[27], while retaining earlier readable facts.
   const input = [...Array.from({length:27}, (_,i)=>({role:"user",content:"EARLY_FACT_"+i})), item, ...tool,
     ...(trigger ? [{type:"compaction_trigger"}] : [])]
   const original = JSON.stringify(input)
   const r = await probe(server, {model, input, stream}, {}, {path, replyText:"UPSTREAM_GENERATED_443"})
   assert.equal(r.status,200,r.output)
   assert.equal(r.calls.filter(c=>c.method===RPC_METHODS.ADD_USER_MESSAGE).length,1)
   const sent = JSON.stringify(r.calls.find(c=>c.method===RPC_METHODS.ADD_USER_MESSAGE).request)
   for (const fact of ["EARLY_FACT_0","EARLY_FACT_26","WIRE_NEXT_443","call_keep_41","tool-result: 9917"]) assert.ok(sent.includes(fact),fact)
   assert.ok(!sent.includes(gap))
   assert.ok(!sent.includes("conversation_summary"))
   for (const hidden of ["private-opaque-xai-state","private-id","gAAAA-foreign-value"]) assert.ok(!sent.includes(hidden))
   assert.ok(r.output.includes("UPSTREAM_GENERATED_443") || r.output.includes("dot-summary-v1:"))
   assert.equal(JSON.stringify(input),original)
  }
 })
}
test("same-request recovery still takes priority over a context-gap marker", async () => {
 const raw="opaque-restore-443"
 const input=[{type:"compaction",encrypted_content:raw}, {type:"compaction",encrypted_content:raw,summary:"WIRE_SUMMARY_443"},...tool]
 const r=await probe(server,{model,input})
 assert.equal(r.status,200)
 const sent=JSON.stringify(r.calls.find(c=>c.method===RPC_METHODS.ADD_USER_MESSAGE).request)
 assert.ok(sent.includes("WIRE_SUMMARY_443"));assert.ok(!sent.includes(gap));assert.ok(!sent.includes(raw))
})
test("non-checkpoint history remains byte-equivalent and nested readable fields survive", () => {
 const visible={role:"assistant",content:[{type:"output_text",text:"KEPT_443"},missing[0]]}
 const input=[visible,...tool]
 const frozen=JSON.stringify(input)
 const normalized=restoreDotCompactionInput(input)
 assert.equal(normalized[0].content[0],visible.content[0])
 assert.equal(normalized[0].content.length,1)
 assert.deepEqual(normalized.slice(1),tool)
 assert.equal(JSON.stringify(input),frozen)
})
test("a checkpoint by itself or alongside instructions/metadata does not invent a task", async () => {
 for (const input of [[missing[0]],[missing[2]],[missing[0],{type:"additional_tools",tools:[]}],
   [missing[0],{role:"system",content:"not a conversation turn"}]]) {
  const r=await probe(server,{model,input})
  assert.equal(r.status,400);assert.equal(r.calls.length,0)
 }
})
test("malformed recognized carrier, excessive summary and privileged role stay rejected", async () => {
 for(const bad of [
  {type:"compaction",encrypted_content:"dot-summary-v1:!"},
  {type:"compaction",encrypted_content:"sub2api-compact-v1:_w."},
  {type:"compaction",summary:"x".repeat(256*1024+1)},
  {role:"system",content:[missing[0]]},
 ]) {
  const r=await probe(server,{model,input:[bad,...tool]})
  assert.equal(r.status,400);assert.equal(r.calls.length,0)
 }
})
test("missing compact does not convert upstream rate limit to fake HTTP 200", async () => {
 const r=await probe(server,{model,input:[missing[0],...tool]}, {}, {status:429})
 assert.equal(r.status,429);assert.equal(r.calls.filter(c=>c.method===RPC_METHODS.ADD_USER_MESSAGE).length,0)
})
test("gap does not establish full-history proof or remove previous_response_id", async () => {
 const body={model,previous_response_id:"resp_missing_443",input:[missing[0],{role:"assistant",content:"partial tail"},...tool]}
 const p=parseResponsesRequest(body)
 assert.equal(p.previousResponseId,body.previous_response_id);assert.equal(p.canReplayFullHistory,false)
 const res=await executeProtocolRequest(p,{accessToken:"synthetic",sessionScope:"73:19"},{
  sessionManager:new AeonChildSessionManager(),warmPool:false,fetchImpl:()=>assert.fail("cannot replay an unavailable pointer"),
 })
 assert.equal(res.status,400);assert.ok(["previous_response_not_found","tool_result_thread_not_found"].includes((await res.json()).error.code))
})
test("gap alone cannot qualify delta-only tool results for fresh generation", async () => {
 const parsed=parseResponsesRequest({model,input:[missing[0],tool[1]]})
 const res=await executeProtocolRequest(parsed,{accessToken:"synthetic",sessionScope:"73:19"},{
  sessionManager:new AeonChildSessionManager(),warmPool:false,fetchImpl:()=>assert.fail("unproven tool delivery cannot be replayed"),
 })
 assert.equal(res.status,400);assert.equal((await res.json()).error.code,"tool_result_thread_not_found")
})
test("valid locally encoded summary still retains facts without a gap", async () => {
 const r=await probe(server,{model,input:[{type:"compaction",encrypted_content:encodeDotSummary("WIRE_SUMMARY_443")},...tool]})
 assert.equal(r.status,200)
 const sent=JSON.stringify(r.calls.find(c=>c.method===RPC_METHODS.ADD_USER_MESSAGE).request)
 assert.ok(sent.includes("WIRE_SUMMARY_443"));assert.ok(!sent.includes(gap))
})

test("missing metadata is removed without injecting any synthetic text or changing tail objects", () => {
 const first={role:"user",content:"FIRST_443"}
 const input=[first,missing[0],...tool]
 const restored=restoreDotCompactionInput(input)
 assert.deepEqual(restored,[first,...tool])
 assert.equal(restored[0],first)
 for(let i=0;i<tool.length;i++) assert.equal(restored[i+1],tool[i])
 assert.ok(!JSON.stringify(restored).includes(gap))
 const nested={role:"assistant",content:[missing[0]]}
 const next=restoreDotCompactionInput([first,nested,...tool])
 assert.deepEqual(next,[first,...tool])
})
test("nested empty assistant is not evidence to replay an unknown tool delivery", async () => {
 const parsed=parseResponsesRequest({model,input:[{role:"assistant",content:[missing[0]]},tool[1]]})
 const res=await executeProtocolRequest(parsed,{accessToken:"synthetic",sessionScope:"73:19"},{
  sessionManager:new AeonChildSessionManager(),warmPool:false,fetchImpl:()=>assert.fail("cannot replay unavailable pending tool"),
 })
 assert.equal(res.status,400);assert.equal((await res.json()).error.code,"tool_result_thread_not_found")
})
