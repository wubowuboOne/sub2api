package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// For *locally synthesized* Responses compaction items only. Clients may echo
// nothing but type + encrypted_content. Keep both the already-public summary
// and (for Grok) its exact original provider state in that one field. The
// first '.' terminates raw-url base64; everything after it is opaque. This is
// a wire codec, not encryption, a provenance claim, or an account selector.
const localCompactPrefix = "sub2api-compact-v1:"
const maxLocalCompactSummary = 256 << 10
const maxLocalCompactState = 1 << 20

var errLocalCompact = errors.New("invalid Sub2API compaction item")

func encodeLocalCompact(summary, nativeState string) (string, bool) {
	if len(summary) > maxLocalCompactSummary || strings.TrimSpace(summary) == "" || !utf8.ValidString(summary) ||
		len(nativeState) > maxLocalCompactState || !utf8.ValidString(nativeState) {
		return "", false
	}
	return localCompactPrefix + base64.RawURLEncoding.EncodeToString([]byte(summary)) + "." + nativeState, true
}

func readLocalCompact(value string) (summary, nativeState string, err error) {
	raw, ok := strings.CutPrefix(strings.TrimLeftFunc(value, unicode.IsSpace), localCompactPrefix)
	maxEncoded := base64.RawURLEncoding.EncodedLen(maxLocalCompactSummary)
	if !ok || len(raw) > maxEncoded+1+maxLocalCompactState {
		return "", "", errLocalCompact
	}
	text, state, ok := strings.Cut(raw, ".")
	if !ok || text == "" || len(text) > maxEncoded || len(state) > maxLocalCompactState || !utf8.ValidString(state) {
		return "", "", errLocalCompact
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(text)
	if err != nil || !utf8.Valid(b) || strings.TrimSpace(string(b)) == "" || base64.RawURLEncoding.EncodeToString(b) != text {
		return "", "", errLocalCompact
	}
	return string(b), state, nil
}

// A full client item may have more readable parts than the compact carrier.
// Keep them in field order just like the Dot reader; do not print hidden
// state or flatten attachments/tool objects into an apparent text summary.
func mergeLocalCompactText(summary string, item gjson.Result) (string, error) {
	blocks := []string{summary}
	total := len(summary)
	for _, key := range []string{"summary", "content", "text"} {
		v := item.Get(key)
		var lines []string
		n := 0
		part := func(p gjson.Result) bool {
			if p.IsObject() {
				switch p.Get("type").String() {
				case "", "summary_text", "reasoning_text", "text", "input_text", "output_text":
				default:
					return true
				}
				p = p.Get("text")
			}
			if p.Type != gjson.String || strings.TrimSpace(p.String()) == "" {
				return true
			}
			if len(lines) > 0 {
				n++
			}
			n += len(p.String())
			if n > maxLocalCompactSummary {
				return false
			}
			lines = append(lines, p.String())
			return true
		}
		if v.IsArray() {
			v.ForEach(func(_, p gjson.Result) bool { return part(p) })
		} else {
			part(v)
		}
		if n > maxLocalCompactSummary {
			return "", errLocalCompact
		}
		if len(lines) == 0 {
			continue
		}
		text := strings.Join(lines, "\n")
		if slices.Contains(blocks, text) {
			continue
		}
		total += 1 + len(text)
		if total > maxLocalCompactSummary {
			return "", errLocalCompact
		}
		blocks = append(blocks, text)
	}
	return strings.Join(blocks, "\n"), nil
}

// Operate only on tagged input items. Raw-copy unchanged spans so a tool
// result, call ID, 64-bit number or unknown history item cannot change. Return
// no partial body on failure. Never interpret an untagged string as plaintext.
func expandLocalCompactions(body []byte, grok bool) ([]byte, bool, error) {
	if !bytes.Contains(body, []byte(localCompactPrefix)) && !bytes.Contains(body, []byte("\\u")) {
		return body, false, nil
	}
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return body, false, nil
	}
	var out bytes.Buffer
	pos := 0
	var err error
	replace := func(item gjson.Result, role string, nested bool) {
		if !isResponsesCompactionItemType(item.Get("type").String()) {
			return
		}
		raw := item.Get("encrypted_content")
		if raw.Type != gjson.String || !strings.HasPrefix(strings.TrimLeftFunc(raw.String(), unicode.IsSpace), localCompactPrefix) {
			return
		}
		var summary, state string
		summary, state, err = readLocalCompact(raw.String())
		if err != nil {
			return
		}
		summary, err = mergeLocalCompactText(summary, item)
		if err != nil {
			return
		}
		var result []byte
		switch {
		case nested && (role != "assistant" && role != "user" || grok && state != ""):
			// Don't elevate a client checkpoint into instructions, or lose
			// Grok's native state by silently flattening it into a text part.
			err = errLocalCompact
			return
		case nested:
			kind := "input_text"
			if role == "assistant" {
				kind = "output_text"
			}
			result, err = json.Marshal(map[string]string{"type": kind, "text": summary})
		case grok && state != "":
			result, err = sjson.SetBytes([]byte(item.Raw), "encrypted_content", state)
			if err == nil {
				result, err = sjson.SetBytes(result, "summary", []map[string]string{{"type": "summary_text", "text": summary}})
			}
		default:
			result, err = json.Marshal(map[string]any{"type": "message", "role": "assistant", "content": []map[string]string{{"type": "output_text", "text": "<conversation_summary>\n" + summary + "\n</conversation_summary>"}}})
		}
		if err != nil {
			return
		}
		end := item.Index + len(item.Raw)
		if item.Index < pos || end > len(body) || !bytes.Equal(body[item.Index:end], []byte(item.Raw)) {
			err = errLocalCompact
			return
		}
		out.Write(body[pos:item.Index])
		out.Write(result)
		pos = end
	}
	input.ForEach(func(_, item gjson.Result) bool {
		if isResponsesCompactionItemType(item.Get("type").String()) {
			replace(item, "", false)
		} else if parts := item.Get("content"); parts.IsArray() {
			role := item.Get("role").String()
			parts.ForEach(func(_, part gjson.Result) bool { replace(part, role, true); return err == nil })
		}
		return err == nil
	})
	if err != nil {
		return nil, false, err
	}
	if pos == 0 {
		return body, false, nil
	}
	out.Write(body[pos:])
	return out.Bytes(), true, nil
}
