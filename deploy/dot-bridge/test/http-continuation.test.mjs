import test from "node:test"
import assert from "node:assert/strict"
import { AeonChildSessionManager } from "../lib/aeon-client.mjs"
import { RPC_METHODS } from "../lib/constants.mjs"
import { executeProtocolRequest, parseResponsesRequest } from "../lib/translator.mjs"

// The real chain manager/translator; only the upstream RPC is simulated.
test("Dot HTTP previous_response_id resumes its scoped thread without replaying history", async () => {
 const manager=new AeonChildSessionManager()
 const cred={accessToken:"synthetic-token",accountId:"fixture-account",sessionScope:"73:19"}
 const calls=[]
 const fetchImpl=async (_url,init) => {
  const {method,request}=JSON.parse(init.body);calls.push({method,request})
  if(method===RPC_METHODS.PREWARM) return Response.json({thread:{id:"thread-718",model:request.model}})
  if(method===RPC_METHODS.RESUME) return Response.json({thread:{id:"thread-718"}})
  if(method===RPC_METHODS.ADD_USER_MESSAGE) return Response.json({turn:{id:"turn-718",status:"TURN_STATUS_IN_PROGRESS"},admissionOutcome:"ADD_USER_MESSAGE_RESPONSE_ADMISSION_OUTCOME_STARTED"})
  if(method===RPC_METHODS.ATTACH) {
   const frame=(name,params)=>({result:{notification:{[name]:{params}}}})
   const frames=[
    frame("turnStarted",{threadId:"thread-718",turn:{id:"turn-718"}}),
    frame("itemAgentMessageDelta",{threadId:"thread-718",turnId:"turn-718",itemId:"msg-718",delta:"REMEMBERED_718"}),
    frame("turnCompleted",{threadId:"thread-718",turn:{id:"turn-718",status:"TURN_STATUS_COMPLETED"}}),
   ]
   return new Response(frames.map(f=>JSON.stringify(f)+"\n").join(""),{headers:{"content-type":"application/x-ndjson"}})
  }
  throw new Error("Unexpected RPC "+method)
 }
 const options={sessionManager:manager,fetchImpl,warmPool:false}
 const first=await executeProtocolRequest(parseResponsesRequest({model:"gpt-6.1-sol",input:"Remember ORIGINAL_718"}),cred,options)
 assert.equal(first.status,200)
 const {id}=await first.json()
 assert.equal(manager.getChain(id,cred).threadId,"thread-718")
 const before=calls.length
 const next=await executeProtocolRequest(parseResponsesRequest({model:"gpt-6.1-sol",previous_response_id:id,input:"NEXT_718"}),cred,options)
 assert.equal(next.status,200)
 assert.equal((await next.json()).output_text,"REMEMBERED_718")
 assert.equal(calls.filter(c=>c.method===RPC_METHODS.PREWARM).length,1)
 const delta=calls.slice(before)
 assert.equal(delta.filter(c=>c.method===RPC_METHODS.RESUME).length,1)
 const add=delta.filter(c=>c.method===RPC_METHODS.ADD_USER_MESSAGE)
 assert.equal(add.length,1)
 assert.equal(add[0].request.threadId,"thread-718")
 assert.match(JSON.stringify(add[0]),/NEXT_718/)
 assert.doesNotMatch(JSON.stringify(add[0]),/ORIGINAL_718/)
 for(const [mgr,principal] of [[new AeonChildSessionManager(),cred],[manager,{...cred,sessionScope:"73:20"}]]) {
  const missing=await executeProtocolRequest(parseResponsesRequest({model:"gpt-6.1-sol",previous_response_id:id,input:"NEXT_718"}),principal,{
   sessionManager:mgr,warmPool:false,fetchImpl:()=>assert.fail("unavailable chain must not generate"),
  })
  assert.equal(missing.status,400)
  assert.equal((await missing.json()).error.code,"previous_response_not_found")
 }
})
