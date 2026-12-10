const PREFIX = "dot-summary-v1:"
const GATEWAY_PREFIX = "sub2api-compact-v1:"
const VISIBLE_TEXT_TYPES = new Set(["summary_text","reasoning_text","text","input_text","output_text"])
const MAX_NATIVE_STATE_BYTES = 1024 * 1024
const MAX_COPY_REPLAY_BYTES = 1024 * 1024
const MAX_SUMMARY_BYTES = 256 * 1024

export function compactInputError(message) {
  return Object.assign(new Error(message), { httpStatus: 400, errorType: "invalid_request_error", errorCode: "invalid_compaction" })
}

// Provider-specific portable summary, NOT OpenAI ciphertext or a trusted instruction.
// No in-memory cache/account token is needed to replay it after a worker restart.
export function encodeDotSummary(summary) {
  if (typeof summary !== "string" || !summary.trim() || Buffer.byteLength(summary, "utf8") > MAX_SUMMARY_BYTES) {
    throw compactInputError("Dot compaction summary is empty or too large")
  }
  return PREFIX + Buffer.from(summary, "utf8").toString("base64url")
}

export function isCompactionItem(item) {
  return item?.type === "compaction" || item?.type === "compaction_summary"
}

function decodeSummary(encoded, errorMessage) {
  if (!encoded || encoded.length > Math.ceil(MAX_SUMMARY_BYTES * 4 / 3) || !/^[A-Za-z0-9_-]+$/.test(encoded)) {
    throw compactInputError(errorMessage)
  }
  const bytes = Buffer.from(encoded, "base64url")
  const text = bytes.toString("utf8")
  if (!text.trim() || bytes.length > MAX_SUMMARY_BYTES || bytes.toString("base64url") !== encoded || !Buffer.from(text, "utf8").equals(bytes)) {
    throw compactInputError(errorMessage)
  }
  return text
}

// Before the gateway wire tag existed, the DeepSeek compact adapter copied its
// public model answer verbatim into encrypted_content. Its prompt asks for a
// single <summary> envelope with numbered headings. Recognize that explicit
// legacy syntax only: ordinary prose, printable tokens, arbitrary base64 or
// an ID are not evidence that a provider checkpoint can be read locally.
function legacyGatewaySummary(framed) {
  if (!framed.startsWith("<summary>")) return null
  const s = framed.trimEnd()
  if (!s.endsWith("</summary>")) return null
  const inner = s.slice("<summary>".length, -"</summary>".length)
  if (Buffer.byteLength(inner, "utf8") > MAX_SUMMARY_BYTES) throw compactInputError("Readable compaction summary exceeds 256 KiB")
  if (inner.includes("</summary>") || inner.includes("<summary>")) return null
  const firstHeading = /(?:^|\n)[ \t#*_]*1\.[ \t*_]+Primary Request and Intent\b/i
  const secondHeading = /(?:^|\n)[ \t#*_]*2\.[ \t*_]+Key Technical Concepts\b/i
  if (!firstHeading.test(inner) || !secondHeading.test(inner)) return null
  return inner
}

// Only a missing readable representation is repairable. Invalid encoding,
// conflicting data, size limits and authorization errors are never fallback signals.
const missingRepresentation = Symbol("missing compaction representation")

function readGatewayCarrier(framed) {
  const sep = framed.indexOf(".", GATEWAY_PREFIX.length)
  if (sep < 0 || Buffer.byteLength(framed.slice(sep + 1), "utf8") > MAX_NATIVE_STATE_BYTES) {
    throw compactInputError("Invalid Sub2API compaction payload")
  }
  return {
    text: decodeSummary(framed.slice(GATEWAY_PREFIX.length, sep), "Invalid Sub2API compaction payload"),
    state: framed.slice(sep + 1),
  }
}

// Some clients replay both a projected item and the complete item/done frame.
// Use only evidence in this HTTP request. Never look up conversation text by
// an account-wide ID or guess that a later, unrelated summary covers it.
function requestCheckpointCopies(input) {
  const byWire = new Map(), byId = new Map()
  function remember(table, key, identity, text) {
    if (!key) return
    if (!table.has(key)) {
      table.set(key, { identity, text })
      return
    }
    const prev = table.get(key)
    if (!prev) return // a conflict cannot be undone by another copy
    if ((prev.identity && identity && prev.identity !== identity) || (prev.text && text && prev.text !== text)) {
      table.set(key, null)
      return
    }
    prev.identity ||= identity
    prev.text ||= text
  }
  function visit(item) {
    if (!isCompactionItem(item)) return
    const wire = item.encrypted_content
    if (wire != null && typeof wire !== "string") return
    const hasWire = typeof wire === "string" && !!wire.trim()
    const id = typeof item.id === "string" ? item.id : ""
    // A completed readable-only projection can repair an empty lifecycle
    // frame with that same unique ID. It cannot identify a nonempty blob.
    if (!hasWire && (!id || item.status !== "completed")) return
    let text = null
    try {
      text = readCompactionSummary(item)
    } catch (err) {
      if (!err[missingRepresentation]) throw err
    }
    let nativeWire = hasWire ? wire : ""
    if (hasWire && wire.trimStart().startsWith(GATEWAY_PREFIX)) {
      const carrier = readGatewayCarrier(wire.trimStart())
      // Grok: the exact original state. DeepSeek: its previous gateway
      // implementation put this exact public summary into encrypted_content.
      nativeWire = carrier.state || carrier.text
    }
    if (hasWire && (item.status == null || item.status === "completed")) remember(byWire, nativeWire, id, text)
    // An empty lifecycle frame may use an ID only when there is an actual
    // completed copy in the same input with a single unambiguous wire value.
    remember(byId, id, nativeWire, item.status === "completed" ? text : null)
  }
  for (const it of input) {
    if (isCompactionItem(it)) visit(it)
    else if ((it?.role === "assistant" || it?.role === "user") && Array.isArray(it.content)) {
      for (const part of it.content) visit(part)
    }
  }
  return { byWire, byId }
}

export function readCompactionSummary(item) {
  const opaque = item?.encrypted_content
  // Keep distinct readable fields (Sub2API's readableOpenAI400Compaction
  // iterates both summary and content). De-duplicate whole mirrored fields,
  // not repeated statements within a field. Budget the combined result.
  const blocks = new Set()
  let size = 0
  function add(text) {
    if (blocks.has(text)) return
    size += Buffer.byteLength(text, "utf8") + (blocks.size ? 1 : 0)
    if (size > MAX_SUMMARY_BYTES) throw compactInputError("Readable compaction summary exceeds 256 KiB")
    blocks.add(text)
  }
  if (typeof opaque === "string") {
    const framed = opaque.trimStart()
    if (framed.startsWith(PREFIX)) {
      add(decodeSummary(framed.slice(PREFIX.length).trimEnd(), "Invalid Dot compaction payload"))
    } else if (framed.startsWith(GATEWAY_PREFIX)) {
      // Only the first segment is a public summary. The optional tail belongs
      // to Grok: never decode it, send it to Dot, or include it in diagnostics.
      add(readGatewayCarrier(framed).text)
    } else {
      const legacy = legacyGatewaySummary(framed)
      if (legacy !== null) add(legacy)
    }
  }
  for (const field of [item?.summary, item?.content, item?.text]) {
    const lines = []
    let fieldSize = 0
    for (const part of Array.isArray(field) ? field : [field]) {
      if (part?.type && !VISIBLE_TEXT_TYPES.has(part.type)) continue
      const text = typeof part === "string" ? part : part?.text
      if (typeof text !== "string" || !text.trim()) continue
      fieldSize += Buffer.byteLength(text, "utf8") + (lines.length ? 1 : 0)
      if (fieldSize > MAX_SUMMARY_BYTES) throw compactInputError("Readable compaction summary exceeds 256 KiB")
      lines.push(text)
    }
    if (lines.length) add(lines.join("\n"))
  }
  if (blocks.size) return [...blocks].join("\n")
  // Do not drop the only history or feed another provider's ciphertext to the model.
  const recovery = typeof opaque === "string" && opaque.trim()
    ? "resume with the provider that created it or resend full history without this item"
    : "resend the completed compaction item or the full history without this empty item"
  throw Object.assign(compactInputError("This compaction item has no readable Dot summary; " + recovery), { [missingRepresentation]: true })
}

// A missing optional checkpoint must not veto usable conversation input.
// Count only representations consumed by the translator, not instructions,
// tool declarations, ciphertext, item references, or invented fallback text.
function hasReadableReplayInput(input) {
  const text = v => typeof v === "string" && !!v.trim()
  function part(p) {
    if (typeof p === "string") return text(p)
    if (!p || typeof p !== "object") return false
    if (isCompactionItem(p)) {
      try { return !!readCompactionSummary(p) } catch { return false }
    }
    if ((!p.type || ["text", "input_text", "output_text"].includes(p.type)) && text(p.text)) return true
    return (p.type === "input_image" || p.type === "image_url") &&
      (text(p.image_url) || text(p.image_url?.url))
  }
  return input.some(item => {
    if (typeof item === "string") return text(item)
    if (!item || typeof item !== "object") return false
    if (isCompactionItem(item)) return part(item)
    if (item.type === "function_call_output" || item.type === "custom_tool_call_output") {
      const v = item.output
      return text(v) || (v != null && typeof v === "object" && JSON.stringify(v) !== "{}" && JSON.stringify(v) !== "[]")
    }
    if (item.type === "input_text" || item.type === "input_image") return part(item)
    if (item.type && item.type !== "message") return false
    const role = item.role || "user"
    if (role !== "assistant" && role !== "user") return false
    return text(item.content) || (Array.isArray(item.content) && item.content.some(part))
  })
}

export function restoreDotCompactionInput(input, { onContextGap } = {}) {
  if (!Array.isArray(input)) return input
  let copies
  let expandedBytes = 0
  let readableInput
  function resolve(item) {
    try {
      return readCompactionSummary(item)
    } catch (err) {
      if (!err[missingRepresentation] ||
          (item.status != null && item.status !== "in_progress" && item.status !== "completed")) throw err
      const wire = item.encrypted_content
      if (wire != null && typeof wire !== "string") throw err
      copies ??= requestCheckpointCopies(input)
      const id = typeof item.id === "string" ? item.id : ""
      const hasWire = !!wire?.trim()
      const found = hasWire ? copies.byWire.get(wire) : copies.byId.get(id)
      if (!found?.text || (hasWire && id && found.identity && found.identity !== id)) {
        err.compactionCopy = found === null ? "conflicting" : !found ? "missing"
          : !found.text ? "incomplete" : "identity_mismatch"
        throw err
      }
      // Bound amplification if a small input references a large copy thousands of times.
      expandedBytes += Buffer.byteLength(found.text, "utf8")
      if (expandedBytes > MAX_COPY_REPLAY_BYTES) throw compactInputError("Repeated compaction copies exceed the replay limit")
      return found.text
    }
  }
  function resolveAt(item, path) {
    try { return resolve(item) } catch (err) {
      // Only genuinely missing representations may be skipped. Bad
      // encodings, size limits, roles and invalid wire types still fail.
      if (err?.[missingRepresentation] &&
          (item.encrypted_content == null || typeof item.encrypted_content === "string") &&
          (item.status == null || item.status === "in_progress" || item.status === "completed") &&
          (readableInput ??= hasReadableReplayInput(input))) {
        onContextGap?.(path)
        return null
      }
      if (err?.errorCode === "invalid_compaction") {
        // Fixed categories + numeric input location only. Never expose IDs,
        // ciphertext, summary values, credentials, or any body-derived text.
        const wire = item.encrypted_content
        const representation = wire == null || wire === "" ? "empty"
          : typeof wire !== "string" ? "invalid_type"
          : wire.trimStart().startsWith(PREFIX) ? "dot_v1"
          : wire.trimStart().startsWith(GATEWAY_PREFIX) ? "sub2api_v1" : "unrecognized"
        const field = key => Object.hasOwn(item, key) ? "present" : "absent"
        err.param = path
        err.message += " [dot_compaction path=" + path + "; wire=" + representation
          + "; summary=" + field("summary") + "; content=" + field("content")
          + "; text=" + field("text") + "; copy=" + (err.compactionCopy || "not_checked") + "]"
      }
      throw err
    }
  }
  return input.flatMap((item, index) => {
    const path = "input[" + index + "]"
    if (isCompactionItem(item)) {
      const text = resolveAt(item, path)
      // Missing optional metadata produces no synthetic conversation turn.
      if (text === null) return []
      return [{ role: "assistant", content: [{ type: "output_text", text: "<conversation_summary>\n" + text + "\n</conversation_summary>" }] }]
    }
    if (Array.isArray(item?.content)) {
      let changed = false
      const content = item.content.flatMap((part, partIndex) => {
        if (!isCompactionItem(part)) return [part]
        if (item.role !== "assistant" && item.role !== "user") throw compactInputError("Compaction must be supplied as conversation history")
        changed = true
        const text = resolveAt(part, path + ".content[" + partIndex + "]")
        return text === null ? [] : [{ type: item.role === "assistant" ? "output_text" : "input_text", text }]
      })
      if (!changed) return [item]
      // An empty former assistant placeholder must not prove full-history replay.
      return content.length ? [{ ...item, content }] : []
    }
    return [item]
  })
}
