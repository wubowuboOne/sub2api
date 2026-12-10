const PREFIX = "dot-summary-v1:"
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

export function readCompactionSummary(item) {
  const opaque = item?.encrypted_content
  if (typeof opaque === "string" && opaque.startsWith(PREFIX)) {
    const encoded = opaque.slice(PREFIX.length)
    if (!encoded || encoded.length > Math.ceil(MAX_SUMMARY_BYTES * 4 / 3) + 4 || !/^[A-Za-z0-9_-]+$/.test(encoded)) {
      throw compactInputError("Invalid Dot compaction payload")
    }
    const bytes = Buffer.from(encoded, "base64url")
    const text = bytes.toString("utf8")
    if (!text.trim() || bytes.length > MAX_SUMMARY_BYTES || bytes.toString("base64url") !== encoded || !Buffer.from(text, "utf8").equals(bytes)) {
      throw compactInputError("Invalid Dot compaction payload")
    }
    return text
  }
  // An empty summary array (or a non-text block) must not mask readable content/text.
  for (const field of [item?.summary, item?.content, item?.text]) {
    const lines = []
    let size = 0
    for (const part of Array.isArray(field) ? field : [field]) {
      const text = typeof part === "string" ? part : part?.text
      if (typeof text !== "string" || !text.trim()) continue
      size += Buffer.byteLength(text, "utf8") + (lines.length ? 1 : 0)
      if (size > MAX_SUMMARY_BYTES) throw compactInputError("Readable compaction summary exceeds 256 KiB")
      lines.push(text)
    }
    if (lines.length) return lines.join("\n").trim()
  }
  // Do not drop the only history or feed another provider's ciphertext to the model.
  const recovery = typeof opaque === "string" && opaque.trim()
    ? "resume with the provider that created it or resend full history without this item"
    : "resend the completed compaction item or the full history without this empty item"
  throw compactInputError("This compaction item has no readable Dot summary; " + recovery)
}

export function restoreDotCompactionInput(input) {
  if (!Array.isArray(input)) return input
  return input.map(item => {
    if (isCompactionItem(item)) {
      return { role: "assistant", content: [{ type: "output_text", text: "<conversation_summary>\n" + readCompactionSummary(item) + "\n</conversation_summary>" }] }
    }
    if (Array.isArray(item?.content)) {
      return { ...item, content: item.content.map(part => isCompactionItem(part)
        ? { type: item.role === "assistant" ? "output_text" : "input_text", text: readCompactionSummary(part) }
        : part) }
    }
    return item
  })
}