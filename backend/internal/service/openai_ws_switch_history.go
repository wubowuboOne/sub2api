package service

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// A compaction trigger belongs to the just-completed turn. Use the same
// checkpoint boundary for native sockets, passthrough and the HTTP bridge.
func openAIWSNextDeliveredHistory(input, output []json.RawMessage) []json.RawMessage {
	if n := len(input); n == 0 || gjson.GetBytes(input[n-1], "type").Str != openAICompactionTriggerItemType {
		return combineOpenAIWSReplayItems(input, output)
	}
	next, _ := openAIWSBridgeNextHistory(PlatformOpenAI, input, nil, &OpenAIForwardResult{
		wsReplayInput: output, wsAccountFailoverReplayInput: output,
	})
	return next
}

func openAIWSLastCheckpoint(items []json.RawMessage) (int, string) {
	for i := len(items) - 1; i >= 0; i-- {
		item := parseRawJSONView(items[i])
		if isResponsesCompactionItemType(item.Get("type").Str) {
			if opaque := item.Get("encrypted_content").Str; strings.TrimSpace(opaque) != "" {
				return i, opaque
			}
		}
	}
	return -1, ""
}

// A client can omit output-only assistant metadata when replaying a complete
// prefix. Compare whole JSON values, never just message text or tool IDs. Only
// the retained, delivered version is used to construct the resulting prefix.
func openAIWSSameDeliveredItem(prior, current json.RawMessage) bool {
	if bytes.Equal(bytes.TrimSpace(prior), bytes.TrimSpace(current)) {
		return true
	}
	if openAIWSRawItemsHasPrefix([]json.RawMessage{current}, []json.RawMessage{prior}) {
		return true
	}
	item := parseRawJSONView(prior)
	if item.Get("type").Str != "message" || item.Get("role").Str != "assistant" {
		return false
	}
	var old, next map[string]any
	if decodeOpenAIJSONUseNumber(prior, &old) != nil || decodeOpenAIJSONUseNumber(current, &next) != nil {
		return false
	}
	if _, exists := next["id"]; !exists && item.Get("id").Type == gjson.String {
		delete(old, "id")
	}
	if _, exists := next["status"]; !exists && item.Get("status").Str == "completed" {
		delete(old, "status")
	}
	a, errA := json.Marshal(old)
	b, errB := json.Marshal(next)
	return errA == nil && errB == nil && bytes.Equal(a, b)
}

func openAIWSDeliveredPrefix(prior, current []json.RawMessage) int {
	for i := range min(len(prior), len(current)) {
		if !openAIWSSameDeliveredItem(prior[i], current[i]) {
			return i
		}
	}
	return min(len(prior), len(current))
}

// Return the actual wire history and the new items that still require tool
// delivery checks. A new checkpoint starts an independent window. A repeated
// one anchors the delivered turns, even if the client only echoes part of them.
func openAIWSMergeDeliveredHistory(prior, current []json.RawMessage) (merged, delta []json.RawMessage) {
	prefix := prior
	idx, checkpoint := openAIWSLastCheckpoint(current)
	if idx >= 0 {
		old, previous := openAIWSLastCheckpoint(prior)
		if old < 0 || previous != checkpoint {
			return current, nil
		}
		// Keep instructions omitted on a delta. Only insert genuinely new
		// instructions before the anchor, never new tool or message history.
		shared := openAIWSDeliveredPrefix(prior[:old], current[:idx])
		if shared < idx {
			extra := current[shared:idx]
			for _, raw := range extra {
				item := parseRawJSONView(raw)
				role, kind := item.Get("role").Str, item.Get("type").Str
				if (kind != "message" && kind != "") || (role != "developer" && role != "system") {
					return combineOpenAIWSReplayItems(prior, current), current
				}
			}
			prefix = combineOpenAIWSReplayItems(combineOpenAIWSReplayItems(prior[:old], extra), prior[old:])
		}
		prior, current = prior[old+1:], current[idx+1:]
	}
	// A repeated user utterance alone is not evidence of a replay. Only
	// trim a partial echo through the last matching assistant turn.
	delta = current
	if idx >= 0 || len(current) >= len(prior) {
		common := openAIWSDeliveredPrefix(prior, current)
		if common == len(prior) {
			delta = current[common:]
		} else if idx >= 0 {
			for i := common - 1; i >= 0; i-- {
				item := parseRawJSONView(prior[i])
				if item.Get("type").Str == "message" && item.Get("role").Str == "assistant" {
					delta = current[i+1:]
					break
				}
			}
		}
	}
	return combineOpenAIWSReplayItems(prefix, delta), delta
}

// Compatibility mode intentionally has no agent-owner manager. Reuse its
// connection-local history, but only after a successful terminal client write.
func (h *openAIWSAccountReplayHistory) legacyModelSwitch(c *gin.Context, account *Account, source []byte) []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	model := strings.TrimSpace(gjson.GetBytes(source, "model").Str)
	priorModel := strings.TrimSpace(gjson.GetBytes(h.payload, "model").Str)
	if h.invalidated || !h.complete || !h.outputComplete || h.lastResponseID == "" ||
		model == "" || priorModel == "" || model == priorModel || !openAIWSPlaintextBridgeAccount(account) ||
		gjson.GetBytes(source, "previous_response_id").Str != h.lastResponseID || !openAIWSModelSwitchSourceSelfContained(source) ||
		openAIWSBridgeFrameIdentity(c, h.payload).conflicts(openAIWSBridgeFrameIdentity(c, source)) {
		return source
	}
	oldWindow, nextWindow := openAIWSPayloadCodexWindowID(h.payload), openAIWSPayloadCodexWindowID(source)
	root := RemovePreviousResponseIDFromBody(source)
	if oldWindow == "" || nextWindow == "" || oldWindow == nextWindow {
		current, ok := openAIWSSwitchItems(source)
		if !ok || len(h.input) == 0 || ResponsesWSBridgeReplayItemsBytes(current) > openAIWSAccountReplayHistoryMaxBytes {
			return source
		}
		items, _ := openAIWSMergeDeliveredHistory(h.input, current)
		if ResponsesWSBridgeReplayItemsBytes(items) > openAIWSAccountReplayHistoryMaxBytes {
			return source
		}
		var err error
		root, err = setOpenAIWSPayloadInputSequence(root, items, true)
		if err != nil {
			return source
		}
	}
	if !openAIWSIndependentWindow(root) || !openAIWSModelSwitchSourceSelfContained(root) {
		return source
	}
	return root
}
