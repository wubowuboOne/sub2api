import { executeCompactRequest, hasCompactionTrigger } from "./lib/compact.mjs"
import { createServer } from "node:http"
import { Readable } from "node:stream"
import { pipeline } from "node:stream/promises"
import { HttpsProxyAgent } from "https-proxy-agent"
import { SocksProxyAgent } from "socks-proxy-agent"
import fetch from "node-fetch"

import { MAX_MODEL_CONTEXT_WINDOW, normalizeEffort } from "./lib/constants.mjs"
import { AeonChildSessionManager } from "./lib/aeon-client.mjs"
import { classifyProtocolError, executeProtocolRequest, parseResponsesRequest } from "./lib/translator.mjs"

const maxBodyBytes = 32 * 1024 * 1024
const sessionManager = new AeonChildSessionManager()

function sendJSON(res, status, value) {
  const payload = Buffer.from(JSON.stringify(value))
  res.writeHead(status, {
    "content-type": "application/json; charset=utf-8",
    "content-length": payload.length,
    "cache-control": "no-store",
  })
  res.end(payload)
}

function readBody(req) {
  return new Promise((resolve, reject) => {
    const chunks = []
    let total = 0
    req.on("data", (chunk) => {
      total += chunk.length
      if (total > maxBodyBytes) {
        reject(Object.assign(new Error("Request body is too large"), { httpStatus: 413 }))
        return
      }
      chunks.push(chunk)
    })
    req.on("end", () => resolve(Buffer.concat(chunks)))
    req.on("error", reject)
    req.on("aborted", () => reject(Object.assign(new Error("Request was aborted"), { httpStatus: 499 })))
  })
}

function createProxyAgent(proxyURL) {
  if (!proxyURL) return undefined
  const url = new URL(proxyURL)
  if (url.protocol === "http:" || url.protocol === "https:") return new HttpsProxyAgent(url)
  if (url.protocol === "socks5:" || url.protocol === "socks5h:") return new SocksProxyAgent(url)
  throw new Error("Unsupported Dot Cloud account proxy protocol")
}

function proxyFetch(proxyURL) {
  const agent = createProxyAgent(proxyURL)
  const fetchImpl = async (input, init = {}) => {
    const upstream = await fetch(input, { ...init, agent, redirect: "error" })
    const body = upstream.body ? Readable.toWeb(upstream.body) : null
    return new Response(body, {
      status: upstream.status,
      statusText: upstream.statusText,
      headers: upstream.headers,
    })
  }
  return { fetchImpl, agent }
}

async function pipeResponse(webResponse, res) {
  res.statusCode = webResponse.status
  for (const name of ["content-type", "retry-after", "cache-control", "x-request-id"]) {
    const value = webResponse.headers.get(name)
    if (value) res.setHeader(name, value)
  }
  if (!webResponse.body) {
    res.end()
    return
  }
  await pipeline(Readable.fromWeb(webResponse.body), res)
}

const server = createServer(async (req, res) => {
  const pathname = new URL(req.url || "/", "http://dot.invalid").pathname
  if (req.method === "GET" && pathname === "/healthz") {
    return sendJSON(res, 200, { ok: true })
  }
  const compactPath = pathname === "/internal/v1/responses/compact"
  if (req.method !== "POST" || (pathname !== "/internal/v1/responses" && !compactPath)) {
    return sendJSON(res, 404, { error: { message: "Not found", type: "not_found" } })
  }

  const accessToken = String(req.headers["x-sub2api-upstream-token"] || "").trim()
  if (!accessToken) {
    return sendJSON(res, 401, { error: { message: "OpenAI OAuth access token is missing", type: "authentication_error" } })
  }

  const controller = new AbortController()
  let requestDone = false
  let proxyAgent
  res.on("close", () => {
    if (!res.writableEnded) controller.abort(new Error("Downstream client disconnected"))
  })

  try {
    const raw = await readBody(req)
    let body
    try {
      body = raw.length ? JSON.parse(raw.toString("utf8")) : {}
    } catch {
      return sendJSON(res, 400, { error: { message: "Invalid JSON body", type: "invalid_request_error" } })
    }

    if (!body || typeof body !== "object" || Array.isArray(body)) {
      return sendJSON(res, 400, { error: { message: "Expected a JSON request object", type: "invalid_request_error" } })
    }
    const sessionScope = String(req.headers["x-sub2api-session-scope"] || "").trim()
    if (!sessionScope) {
      return sendJSON(res, 400, { error: { message: "Missing gateway session scope", type: "invalid_request_error" } })
    }
    // Go has already applied the group's tier and the global Fast/Flex policy.
    // Do not re-enable a filtered tier or reinterpret Fast through worker defaults.
    // Keep reasoning fields untouched so the downstream effort remains authoritative.
    const canonicalBody = { ...body, service_tier: body.service_tier ?? "default", speed: undefined }
    const defaults = {
      defaultEffort: normalizeEffort(process.env.DOT_BRIDGE_DEFAULT_EFFORT, "max"),
      modelContextWindow: MAX_MODEL_CONTEXT_WINDOW,
      reasoningSummary: true,
    }
    const compact = compactPath || hasCompactionTrigger(body)
    const parsed = compact ? canonicalBody : parseResponsesRequest(canonicalBody, defaults)
    const execute = compact
      ? (data, cred, options) => executeCompactRequest(data, cred, options, defaults, { nativeV2: !compactPath })
      : executeProtocolRequest
    const { fetchImpl, agent } = proxyFetch(String(req.headers["x-sub2api-proxy-url"] || "").trim())
    proxyAgent = agent
    const webResponse = await execute(
      parsed,
      {
        accessToken,
        accountId: String(req.headers["x-sub2api-openai-account-id"] || "").trim(),
        userId: "",
        email: "",
        isFedramp: req.headers["x-sub2api-openai-fedramp"] === "true",
        sessionScope,
      },
      {
        warmPool: false,
        sessionManager,
        fetchImpl,
        signal: controller.signal,
        imageRoute: "dot",
      },
    )
    await pipeResponse(webResponse, res)
    requestDone = true
  } catch (err) {
    if (res.headersSent) {
      if (!res.writableEnded) res.end()
    } else {
      if (res.destroyed) return
      const info = classifyProtocolError("responses", err)
      if (info.retryAfter) res.setHeader("retry-after", info.retryAfter)
      sendJSON(res, info.httpStatus || err?.httpStatus || 500, {
        error: {
          message: info.message || err?.message || "Dot bridge request failed",
          type: info.type || "server_error",
          code: info.code,
          ...(info.param ? { param: info.param } : {}),
        },
      })
    }
  } finally {
    proxyAgent?.destroy()
    if (!requestDone && !res.writableEnded && controller.signal.aborted) res.destroy()
  }
})

// Sub2API owns the private Unix socket and passes its listener as descriptor 3.
// Its lifetime pipe reaches EOF if the gateway stops or is killed.
process.stdin.once("end", () => process.exit(0))
process.stdin.resume()
server.listen({ fd: 3 })
