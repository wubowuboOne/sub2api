import test from 'node:test'
import assert from 'node:assert/strict'
import { AeonChildSessionManager } from '../lib/aeon-client.mjs'
import { executeProtocolRequest, parseResponsesRequest } from '../lib/translator.mjs'
import { RPC_METHODS as R } from '../lib/constants.mjs'
const cred={accessToken:'fixture-token',accountId:'fixture-dot',sessionScope:'73:19:diagnostic'}
const frame=(name,params)=>({result:{notification:{[name]:{params}}}})
function stream(tid,text,{truncated=false,overload=false}={}){
 const turnId='turn-'+tid
 const events=overload?[frame('error',{threadId:tid,turnId,willRetry:false,error:{message:'Reconnecting... 5/5',additionalDetails:'Selected model is at capacity. Please try a different model.',codexErrorInfo:{string:'CODEX_ERROR_INFO_STRING_SERVER_OVERLOADED'}}})]:[frame('itemAgentMessageDelta',{threadId:tid,turnId,itemId:'msg-'+tid,delta:text}),...truncated?[]:[frame('turnCompleted',{threadId:tid,turn:{id:turnId,status:'TURN_STATUS_COMPLETED'}})]]
 return new Response(events.map(x=>JSON.stringify(x)+'\n').join(''),{headers:{'content-type':'application/x-ndjson'}})
}
function fixture({failOnce=false,expired=false,truncated=false,overload=false,steered=false}={}){
 const calls=[];let prewarms=0;let adds=0
 const fetchImpl=async(_url,init)=>{
  const {method,request}=JSON.parse(init.body);calls.push({method,request})
  if(method===R.PREWARM)return Response.json({thread:{id:'thread-'+(++prewarms),model:request.model}})
  if(method===R.RESUME)return expired?Response.json({message:'thread not found: '+request.threadId},{status:400}):Response.json({thread:{id:request.threadId}})
  if(method===R.ADD_USER_MESSAGE){
   adds++;if(failOnce&&adds===1)return Response.json({message:'temporarily unavailable'},{status:503})
   if(expired&&request.threadId==='cached-expired')assert.fail('must not send input to a thread after Resume reported it missing')
   return Response.json({turn:{id:'turn-'+request.threadId,status:'TURN_STATUS_IN_PROGRESS'},admissionOutcome:steered?'ADD_USER_MESSAGE_RESPONSE_ADMISSION_OUTCOME_STEERED':'ADD_USER_MESSAGE_RESPONSE_ADMISSION_OUTCOME_STARTED'})
  }
  if(method===R.ATTACH)return stream(request.threadId,prewarms>1?'REMEMBERED_ORIGINAL_492':'FIRST_ANSWER_492',{truncated,overload})
  if(method===R.INTERRUPT_TURN)return Response.json({})
  throw new Error('unexpected RPC '+method)
 }
 return {calls,fetchImpl}
}
const body={model:'gpt-6.2-sol',input:'Remember ORIGINAL_492',reasoning:{effort:'low'},service_tier:'fast'}
function opts(f,m=new AeonChildSessionManager()){return{fetchImpl:f.fetchImpl,sessionManager:m,warmPool:false}}

test('Dot retries transient AddUserMessage with one stable id and StartIfIdle',async()=>{
 const f=fixture({failOnce:true});const response=await executeProtocolRequest(parseResponsesRequest(body),cred,opts(f))
 assert.equal(response.status,200);assert.equal((await response.json()).output_text,'FIRST_ANSWER_492')
 const adds=f.calls.filter(x=>x.method===R.ADD_USER_MESSAGE);assert.equal(adds.length,2);assert.equal(adds[0].request.clientUserMessageId,adds[1].request.clientUserMessageId);assert.equal(adds[0].request.mode,3)
})
test('Dot rebuilds expired previous_response_id with all completed text history',async()=>{
 const f=fixture({expired:true});const manager=new AeonChildSessionManager();const options=opts(f,manager)
 const first=await(await executeProtocolRequest(parseResponsesRequest(body),cred,options)).json()
 const next=await executeProtocolRequest(parseResponsesRequest({...body,previous_response_id:first.id,input:'Which original marker?'}),cred,options)
 assert.equal(next.status,200);assert.equal((await next.json()).output_text,'REMEMBERED_ORIGINAL_492')
 const adds=f.calls.filter(x=>x.method===R.ADD_USER_MESSAGE);assert.equal(adds.length,2)
 const sent=JSON.stringify(adds[1]);for(const s of ['ORIGINAL_492','FIRST_ANSWER_492','Which original marker?'])assert.ok(sent.includes(s),s)
 const other={...cred,sessionScope:'73:20:other'};const before=f.calls.length
 const denied=await executeProtocolRequest(parseResponsesRequest({...body,previous_response_id:first.id,input:'Other tenant'}),other,options)
 assert.equal(denied.status,400);assert.equal(f.calls.length,before)
})
test('Dot drops missing stateless cached thread before submitting full history',async()=>{
 const f=fixture({expired:true});const manager=new AeonChildSessionManager()
 const parsed=parseResponsesRequest({...body,input:[{role:'user',content:'ROOT_492'},{role:'assistant',content:'ANSWER_492'},{role:'user',content:'NEXT_492'}]})
 manager.saveConversationThread(parsed.conversationPrefixHash,{threadId:'cached-expired',model:body.model,cred,principalKey:'',appliedServiceTier:'fast'})
 const response=await executeProtocolRequest(parsed,cred,opts(f,manager));assert.equal(response.status,200)
 assert.equal(f.calls.filter(x=>x.method===R.PREWARM).length,1)
 assert.ok(f.calls.some(x=>x.method===R.RESUME))
})
test('Dot never reports a truncated text stream as completed',async()=>{
 const f=fixture({truncated:true});await assert.rejects(executeProtocolRequest(parseResponsesRequest(body),cred,opts(f)),/before turn completion/)
})
test('Dot preserves upstream capacity details and classifies overload as 503',async()=>{
 const f=fixture({overload:true});await assert.rejects(executeProtocolRequest(parseResponsesRequest(body),cred,opts(f)),e=>e.httpStatus===503&&/at capacity/.test(e.message))
})
test('Dot does not accept a steered message as a new admitted turn',async()=>{
 const f=fixture({steered:true});await assert.rejects(executeProtocolRequest(parseResponsesRequest(body),cred,opts(f)),e=>e.httpStatus===409)
})

test('Dot retries neither authentication failures nor cancelled submissions',async()=>{
 for(const cancelled of [false,true]){
  const f=fixture();const ctl=new AbortController();let adds=0
  const original=f.fetchImpl;f.fetchImpl=async(url,init)=>{const q=JSON.parse(init.body);if(q.method===R.ADD_USER_MESSAGE){adds++;if(cancelled)ctl.abort();return Response.json({message:cancelled?'temporarily unavailable':'token revoked'},{status:cancelled?503:401})}return original(url,init)}
  await assert.rejects(executeProtocolRequest(parseResponsesRequest(body),cred,{...opts(f),signal:ctl.signal}))
  assert.equal(adds,1)
 }
})
test('Dot bounded replay history is evicted without truncation or cross-scope fallback',async()=>{
 const f=fixture();const manager=new AeonChildSessionManager({maxChainReplayBytes:1})
 const first=await(await executeProtocolRequest(parseResponsesRequest(body),cred,opts(f,manager))).json()
 assert.equal(manager.getChain(first.id,cred).historyTurns,null)
 const unavailable=await executeProtocolRequest(parseResponsesRequest({...body,previous_response_id:first.id,input:'which marker?'}),cred,{...opts(f,manager),fetchImpl:async(url,init)=>{const q=JSON.parse(init.body);if(q.method===R.RESUME)return Response.json({message:'thread not found: '+q.request.threadId},{status:400});assert.fail('must not invent missing history')}})
 assert.equal(unavailable.status,400)
 const bounded=new AeonChildSessionManager({maxChainReplayBytes:256,maxReplayBytes:100})
 bounded.saveChain('one','t1',body.model,cred,{historyTurns:[{role:'user',text:'a'.repeat(30)}]})
 bounded.saveChain('two','t2',body.model,cred,{historyTurns:[{role:'user',text:'b'.repeat(30)}]})
 assert.equal(bounded.getChain('one',cred).historyTurns,null)
 assert.equal(bounded.getChain('two',cred).historyTurns[0].text,'b'.repeat(30))
})
test('Dot classifies terminal capacity failure as 503 with readable details',async()=>{
 const f=fixture();const original=f.fetchImpl
 f.fetchImpl=async(url,init)=>{const q=JSON.parse(init.body);if(q.method===R.ATTACH)return new Response(JSON.stringify(frame('turnCompleted',{threadId:'thread-1',turn:{id:'turn-thread-1',status:'TURN_STATUS_FAILED',error:{message:'Cloud turn failed',additionalDetails:'Selected model is at capacity. Please try a different model.',codexErrorInfo:{string:'CODEX_ERROR_INFO_STRING_SERVER_OVERLOADED'}}}}))+String.fromCharCode(10),{headers:{'content-type':'application/x-ndjson'}});return original(url,init)}
 const response=await executeProtocolRequest(parseResponsesRequest(body),cred,opts(f));assert.equal(response.status,503);assert.match((await response.json()).error.message,/at capacity/)
})
