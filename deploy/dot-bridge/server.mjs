import { createServer } from "node:http"
import { timingSafeEqual } from "node:crypto"
import { Readable } from "node:stream"
import { pipeline } from "node:stream/promises"
import { HttpsProxyAgent } from "https-proxy-agent"
import { SocksProxyAgent } from "socks-proxy-agent"
import fetch from "node-fetch"

import { MAX_MODEL_CONTEXT_WINDOW, normalizeEffort, normalizeServiceTier } from "./lib/constants.mjs"
import { AeonChildSessionManager } from "./lib/aeon-client.mjs"
import { classifyProtocolError, executeProtocolRequest, parseResponsesRequest } from "./lib/translator.mjs"

const host = process.env.HOST || "0.0.0.0"
const port = Number(process.env.PORT || 14326)
const bridgeToken = String(process.env.DOT_BRIDGE_INTERNAL_TOKEN || "")
const maxBodyBytes = 32 * 1024 * 1024
const sessionManager = new AeonChildSessionManager()

if (bridgeToken.length < 32) {
  throw new Error("DOT_BRIDGE_INTERNAL_TOKEN must contain at least 32 characters")
}

function sendJSON(res, status, value) {
  const payload = Buffer.from(JSON.stringify(value))
  res.writeHead(status, {
    "content-type": "application/json; charset=utf-8",
    "content-length": payload.length,
    "cache-control": "no-store",
  })
  res.end(payload)
}

function isAuthorized(req) {
  const provided = Buffer.from(String(req.headers["x-dot-bridge-token"] || ""))
  const expected = Buffer.from(bridgeToken)
  return provided.length === expected.length && timingSafeEqual(provided, expected)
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
  const pathname = new URL(req.url || "/", "http://dot-bridge.local").pathname
  if (req.method === "GET" && pathname === "/healthz") {
    return sendJSON(res, 200, { ok: true })
  }
  if (req.method !== "POST" || pathname !== "/internal/v1/responses") {
    return sendJSON(res, 404, { error: { message: "Not found", type: "not_found" } })
  }
  if (!isAuthorized(req)) {
    return sendJSON(res, 403, { error: { message: "Invalid Dot bridge service credential", type: "permission_error" } })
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
    const parsed = parseResponsesRequest(body, {
      defaultEffort: normalizeEffort(process.env.DOT_BRIDGE_DEFAULT_EFFORT, "max"),
      defaultServiceTier: normalizeServiceTier(process.env.DOT_BRIDGE_DEFAULT_SERVICE_TIER, null),
      modelContextWindow: MAX_MODEL_CONTEXT_WINDOW,
      reasoningSummary: true,
    })
    const { fetchImpl, agent } = proxyFetch(String(req.headers["x-sub2api-proxy-url"] || "").trim())
    proxyAgent = agent
    const webResponse = await executeProtocolRequest(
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

server.listen(port, host, () => {
  console.log(`[sub2api-dot-bridge] listening on ${host}:${port}`)
})
