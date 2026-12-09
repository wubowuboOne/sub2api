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
export async function probe(serverPath, body, env = {}, options = {}) {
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
    if (options.status) return { status: options.status, headers: { "content-type": "application/json" }, body: Readable.from([Buffer.from(JSON.stringify({ message: "mock upstream failure" }))]) }
    let payload
    if (method === RPC_METHODS.PREWARM) {
      payload = { thread: { id: "thread-policy", model: request.model }, serviceTier: request.serviceTier || { null: {} } }
    } else if (method === RPC_METHODS.ADD_USER_MESSAGE) {
      payload = { turn: { id: "turn-policy", status: "TURN_STATUS_IN_PROGRESS" }, admissionOutcome: "ADD_USER_MESSAGE_RESPONSE_ADMISSION_OUTCOME_STARTED" }
    } else if (method === RPC_METHODS.ATTACH) {
      const frame = (name, params) => ({ result: { notification: { [name]: { params } } } })
      const frames = [
        frame("turnStarted", { threadId: "thread-policy", turn: { id: "turn-policy" } }),
        frame("itemAgentMessageDelta", { threadId: "thread-policy", turnId: "turn-policy", itemId: "msg-policy", delta: options.replyText ?? "POLICY_OK" }),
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
  Object.assign(req, { method: "POST", url: options.path || "/internal/v1/responses", headers: {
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
  return { calls, status: res.statusCode, prewarmTier: prewarm?.serviceTier?.string ?? null, messageTier: message?.serviceTier?.string ?? null, messageEffort: message?.effort ?? null, output: text }
}
