package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"

	"github.com/tidwall/gjson"
)

// A complete prefix from this transport, never a transferable response ID.
// Pool and bridge already retain it. Passthrough retains only delivered items.
type openAIWSSwitchHistory struct {
	mode, response string
	items          []json.RawMessage
	complete       bool
}

func (r *openAIWSAgentRecovery) clientModel(source []byte) string {
	if model := strings.TrimSpace(gjson.GetBytes(source, "model").Str); model != "" {
		return model
	}
	return openAIWSRecoveryClientModelFromContext(r.c)
}

func (r *openAIWSAgentRecovery) switchingModelLocked(source []byte) bool {
	model := r.clientModel(source)
	return model != "" && r.continuation.model != "" && model != r.continuation.model
}

func (r *openAIWSAgentRecovery) switchPrepared() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.continuation.switchProof != nil
}

// Run before compatibility transforms. The original client frame stays intact
// for admission, owner checking and comparison at the physical write.
func (r *openAIWSAgentRecovery) prepareSwitchLocked(account *Account, source []byte, prior openAIWSSwitchHistory) []byte {
	state := &r.continuation
	if prior.mode == "" || prior.mode != state.mode || !r.switchingModelLocked(source) ||
		!openAIWSPlaintextBridgeAccount(account) || !r.deliveredParentLocked(account, source) ||
		!openAIEncryptedJSONUnambiguous(source) || r.ctx.Err() != nil {
		return source
	}
	if prior.mode == "passthrough" {
		prior = state.passthrough.history
	}
	if !prior.complete || prior.response != r.completedBridge.response || len(prior.items) == 0 {
		return source
	}
	root := RemovePreviousResponseIDFromBody(source)
	if !r.newWindowLocked(source) {
		current, ok := openAIWSSwitchItems(source)
		if !ok {
			return source
		}
		current, delta := openAIWSMergeDeliveredHistory(prior.items, current)
		if !r.switchResultsDelivered(delta) || ResponsesWSBridgeReplayItemsBytes(current) > ResponsesWSBridgeHistoryLimit {
			return source
		}
		var err error
		root, err = setOpenAIWSPayloadInputSequence(root, current, true)
		if err != nil {
			return source
		}
	}
	if !openAIWSIndependentWindow(root) {
		return source
	}
	state.switchProof = &openAIWSReplayProof{anchor: r.completedBridge, mode: prior.mode, frame: sha256.Sum256(source), root: root}
	return root
}

// Replay previous pairs verbatim. A new result must answer the last delivered
// turn, never a call from another model or an earlier, replaced conversation.
func (r *openAIWSAgentRecovery) switchResultsDelivered(delta []json.RawMessage) bool {
	for _, raw := range delta {
		item := gjson.ParseBytes(raw)
		switch item.Get("type").Str {
		case "function_call", "custom_tool_call", "tool_search_call":
			return false
		case "function_call_output", "custom_tool_call_output", "tool_search_output":
			if isStandaloneResponseInput(item) {
				continue
			}
			bridge := r.completedBridge
			key := bridge.model + "\x00" + item.Get("call_id").Str
			call, ok := r.completedTurnTools[key]
			if !ok || call.conflicted || call.accountID != bridge.account || call.config != bridge.config {
				return false
			}
			if r.service.settingService != nil && r.service.settingService.IsOpenAI409OmitEncryptedHistoryEnabled(r.ctx) {
				if observed, ok := r.deliveredTools[key]; !ok || observed.conflicted || observed.fingerprint != call.fingerprint {
					return false
				}
			}
		}
	}
	return true
}

func openAIWSSwitchItems(raw []byte) ([]json.RawMessage, bool) {
	if !ResponsesWSBridgeReplayInputFits(raw, ResponsesWSBridgeHistoryLimit) {
		return nil, false
	}
	body, _, err := normalizeOpenAIWSCodexStringInput(raw)
	if err != nil {
		return nil, false
	}
	items, exists, err := openAIWSExtractNormalizedInputSequence(body)
	return items, err == nil && exists && len(items) > 0
}

// Only the old model can prove delivery of the pointer. The caller creates a
// fresh recovery request for the target model from the pointer-free root.
func (r *openAIWSAgentRecovery) verifySwitchLocked(ctx context.Context, account *Account, source, payload []byte, mode string, proof *openAIWSReplayProof) ([]byte, error) {
	anchor := proof.anchor
	if proof.frame != sha256.Sum256(source) || proof.mode != mode || anchor != r.completedBridge ||
		!r.deliveredParentLocked(account, source) || !r.switchingModelLocked(source) {
		return nil, openAIWSWireRefusal(ctx, "ws_projection_integrity", source, payload)
	}
	if gjson.GetBytes(payload, "previous_response_id").Exists() || !openAIEncryptedJSONUnambiguous(payload) {
		return r.projectionFallbackLocked(source), nil
	}
	if gjson.GetBytes(payload, "conversation").Exists() || gjson.GetBytes(payload, "conversation_id").Exists() {
		return nil, openAIWSWireRefusal(ctx, "ws_projection_integrity", source, payload)
	}
	target := r.clientModel(source)
	if forward, ok := openAIForwardModelFromContext(r.c.Request.Context()); ok && forward.model != "" {
		target = forward.model
	}
	if mode != "passthrough" {
		target = normalizeOpenAIModelForUpstream(account, account.GetMappedModel(target))
	}
	if target == "" || gjson.GetBytes(payload, "model").Str != target {
		return nil, openAIWSWireRefusal(ctx, "ws_projection_integrity", source, payload)
	}
	// Look up the whole restored prefix under the producer, not just the
	// (usually plaintext) delta. Missing known opaque owners stay fatal.
	oldCtx := r.service.WithOpenAIAgentMessageRecovery(r.ctx, r.c, proof.root, r.session, anchor.model)
	old := openAIAgentRecoveryFromContext(oldCtx)
	if old == nil || openAIWSBridgeAnchor(old, account, anchor.response) != anchor || old.keyID <= 0 || old.session == "" {
		return nil, openAIAgentRecoveryError("owner_unavailable")
	}
	if err := r.service.checkOpenAIAgentRecoveryAccount(oldCtx, account); err != nil {
		return nil, err
	}
	for _, key := range old.keys {
		if r.known[key] && !old.known[key] {
			return nil, openAIAgentRecoveryError("owner_unavailable")
		}
	}
	owner, err := r.service.getOpenAIWSStateStore().GetResponseAccount(ctx, old.groupID, anchor.response)
	if err != nil || owner != account.ID {
		return nil, openAIAgentRecoveryError("owner_unavailable")
	}
	expected, _, err := sanitizeOpenAIResponsesInputItemIDs(proof.root)
	if err != nil {
		return nil, err
	}
	digest := openAIAgentRecoveryInputDigest(expected)
	if digest == ([32]byte{}) || (digest != openAIAgentRecoveryInputDigest(payload) &&
		(r.protected == nil || !r.protected.matchesReplayInput(account, payload, r.protected.nativeInputDigest))) {
		return nil, openAIWSWireRefusal(ctx, "ws_projection_integrity", source, payload)
	}
	return proof.root, nil
}

// Protected by the recovery manager lock. A partial write or cancellation
// cannot publish a prefix. Charge retained items to the shared bridge budget.
type openAIWSSocketHistory struct {
	history openAIWSSwitchHistory
	budget  ResponsesWSBridgeHistory
	output  openAIWSHTTPBridgeOutputHistory
}

func (h *openAIWSSocketHistory) clear() {
	if h.budget.bytes != 0 {
		h.budget.Release(h.budget.bytes)
	}
	*h = openAIWSSocketHistory{}
}

func (r *openAIWSAgentRecovery) updateSocketHistory(event string, payload []byte) {
	if r == nil {
		return
	}
	if event == "session.update" && openAIWSPassthroughRequestModelFromSessionFrame(payload) != "" && len(gjson.GetBytes(payload, "session").Map()) == 1 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.continuation.passthrough.clear()
}

func (r *openAIWSAgentRecovery) stageSocketHistoryLocked(account *Account, source []byte, mode string) {
	if mode != "passthrough" || !openAIWSPlaintextBridgeAccount(account) {
		return
	}
	h := &r.continuation.passthrough
	parent := gjson.GetBytes(source, "previous_response_id").Str
	if parent == "" {
		h.clear()
	}
	items, ok := openAIWSSwitchItems(source)
	if !ok || gjson.GetBytes(source, "conversation").Exists() || gjson.GetBytes(source, "conversation_id").Exists() ||
		(parent != "" && (!h.history.complete || parent != h.history.response || !r.sameParentLocked(account, source))) ||
		!h.budget.TryReserve(ResponsesWSBridgeReplayItemsBytes(items)) {
		h.clear()
		return
	}
	items = CloneResponsesWSBridgeReplayItems(items)
	if parent != "" {
		items, _ = openAIWSMergeDeliveredHistory(h.history.items, items)
	}
	h.history = openAIWSSwitchHistory{mode: mode, items: items}
	h.output = openAIWSHTTPBridgeOutputHistory{reserve: h.budget.TryReserve}
}

func (h *openAIWSSocketHistory) delivered(event string, payload []byte) {
	if h.output.reserve == nil {
		return
	}
	if event == "response.output_item.done" || event == "response.completed" || event == "response.done" {
		h.output.delivered(payload)
		if h.output.overflow || (event != "response.output_item.done" && len(gjson.GetBytes(payload, "response.output").Array()) > len(h.output.output)) {
			h.clear()
		}
	}
}

func (h *openAIWSSocketHistory) finish(completed bool, response string) {
	if h.output.reserve == nil {
		return
	}
	if !completed || !h.output.completed || response == "" || response != h.output.responseID || len(h.output.output) == 0 {
		h.clear()
		return
	}
	output := h.output.output
	h.history.items = openAIWSNextDeliveredHistory(h.history.items, output)
	h.history.complete, h.history.response = true, response
	h.output = openAIWSHTTPBridgeOutputHistory{}
	h.budget.Release(h.budget.bytes - ResponsesWSBridgeReplayItemsBytes(h.history.items))
}
