package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"

	"github.com/tidwall/gjson"
)

// One completed response on one authenticated socket. A new context window
// replaces history; a transport fallback instead needs the entire delivered
// prefix. Neither operation authorizes a different account or a retry.
type openAIWSContinuation struct {
	window, pendingWindow     string
	model, pendingModel       string
	identity, pendingIdentity openAIWSBridgeIdentity
	replay                    *openAIWSReplayProof
	switchProof               *openAIWSReplayProof
	projectionFallback        bool
	passthrough               openAIWSSocketHistory
	mode, pendingMode         string
}

type openAIWSReplayProof struct {
	anchor openAIWSBridgeResponseAnchor
	frame  [32]byte
	mode   string
	root   []byte
}

func (r *openAIWSAgentRecovery) commitContinuation() {
	r.continuation.mode = r.continuation.pendingMode
	r.continuation.switchProof = nil
	if r.continuation.pendingWindow != "" {
		r.continuation.window = r.continuation.pendingWindow
	}
	if r.continuation.pendingModel != "" {
		r.continuation.model = r.continuation.pendingModel
	}
	next := r.continuation.pendingIdentity
	if !r.continuation.identity.conflicts(next) {
		if next.thread == "" {
			next.thread = r.continuation.identity.thread
		}
		if next.session == "" {
			next.session = r.continuation.identity.session
		}
	}
	r.continuation.identity = next
	r.continuation.replay = nil
}

func (r *openAIWSAgentRecovery) sameParentLocked(account *Account, source []byte) bool {
	return !r.switchingModelLocked(source) && r.deliveredParentLocked(account, source)
}

func (r *openAIWSAgentRecovery) deliveredParentLocked(account *Account, source []byte) bool {
	if account == nil || !account.IsOpenAI() || r.completedBridge.response == "" || r.completedBridge.account != account.ID ||
		r.completedBridge.response != gjson.GetBytes(source, "previous_response_id").Str ||
		r.continuation.identity.conflicts(openAIWSBridgeFrameIdentity(r.c, source)) ||
		gjson.GetBytes(source, "conversation").Exists() || gjson.GetBytes(source, "conversation_id").Exists() {
		return false
	}
	return r.completedBridge.config == openAIAgentRecoveryConfig(account, r.completedBridge.model)
}

func (r *openAIWSAgentRecovery) keepNativeParent(account *Account, source []byte, reason string) bool {
	if r == nil || reason != "non_input_changed" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sameParentLocked(account, source) && !r.newWindowLocked(source)
}

// Projection is an optimization for continuation/model-switch recovery. It
// must never turn a request-format difference into a gateway error. When the
// proof no longer matches the bytes that will be sent, clear the proof and let
// begin() restore the original frame so the selected upstream can handle it.
func (r *openAIWSAgentRecovery) projectionFallbackLocked(source []byte) []byte {
	r.continuation.replay = nil
	r.continuation.switchProof = nil
	r.continuation.projectionFallback = true
	return source
}

func (r *openAIWSAgentRecovery) newWindowLocked(source []byte) bool {
	next := openAIWSPayloadCodexWindowID(source)
	return next != "" && r.continuation.window != "" && next != r.continuation.window
}

// A pointer-only frame, an item reference or an unpaired tool result cannot
// establish a new root. A trigger alone is not a compaction checkpoint.
func openAIWSIndependentWindow(source []byte) bool {
	if !openAIEncryptedJSONUnambiguous(source) {
		return false
	}
	input := gjson.GetBytes(source, "input")
	if input.Type == gjson.String {
		return strings.TrimSpace(input.Str) != ""
	}
	if !input.IsArray() {
		return false
	}
	root := false
	for _, item := range input.Array() {
		kind := item.Get("type").Str
		switch {
		case kind == "item_reference":
			return false
		case isResponsesCompactionItemType(kind):
			root = root || strings.TrimSpace(item.Get("encrypted_content").Str) != ""
		case (kind == "message" || kind == "") && item.Get("role").Str == "user":
			content := item.Get("content")
			root = root || strings.TrimSpace(content.Str) != "" || (content.IsArray() && len(content.Array()) > 0)
		}
	}
	_, reason := inspectOpenAIWSCompletedTools(source)
	return root && reason == ""
}

// Passthrough has no pool boundary normalizer. Only detach the immediately
// preceding delivered parent. The original frame still goes to begin().
func (r *openAIWSAgentRecovery) passthroughWindow(account *Account, source []byte) []byte {
	if r == nil {
		return source
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.newWindowLocked(source) && r.sameParentLocked(account, source) && openAIWSIndependentWindow(source) {
		return RemovePreviousResponseIDFromBody(source)
	}
	return source
}

// Derive the permitted replay from the committed prefix and client input,
// never the request builder's final bytes. Existing plaintext tool proofs
// still run on their original path.
func (r *openAIWSAgentRecovery) stageReplay(account *Account, source []byte, prior []json.RawMessage, mode string) bool {
	if r == nil || len(prior) == 0 || gjson.GetBytes(source, "previous_response_id").Str == "" ||
		!openAIWSPlaintextBridgeAccount(account) || gjson.GetBytes(source, "store").Type == gjson.True {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.readable != nil || r.protected != nil || !r.sameParentLocked(account, source) || r.newWindowLocked(source) || !openAIEncryptedJSONUnambiguous(source) {
		return false
	}
	clean, _, err := sanitizeOpenAIResponsesInputItemIDs(source)
	if err != nil {
		return false
	}
	items, exists, err := buildOpenAIWSReplayInputSequence(prior, true, clean, true)
	if err != nil || !exists || len(items) == 0 {
		return false
	}
	root, err := setOpenAIWSPayloadInputSequence(RemovePreviousResponseIDFromBody(source), items, true)
	if err != nil {
		return false
	}
	if mode == "http_bridge" && r.service.settingService != nil && r.service.settingService.IsOpenAI409OmitEncryptedHistoryEnabled(r.ctx) && len(openAIAgentRecoveryItemDigests(root)) == 0 {
		return false
	}
	if _, reason := inspectOpenAIWSCompletedTools(root); reason != "" {
		return false
	}
	r.continuation.replay = &openAIWSReplayProof{anchor: r.completedBridge, frame: sha256.Sum256(source), mode: mode, root: root}
	return true
}

// Called under the manager lock, before the ordinary owner, item, input and
// transport checks. A valid projection changes only the request representation.
func (r *openAIWSAgentRecovery) continuationSource(ctx context.Context, account *Account, source, payload []byte, mode string) ([]byte, error) {
	state := &r.continuation
	state.pendingMode = mode
	state.pendingModel = r.clientModel(source)
	state.pendingWindow = openAIWSPayloadCodexWindowID(source)
	if state.window == "" && state.pendingWindow == "" && r.c != nil && r.c.Request != nil {
		state.pendingWindow = strings.TrimSpace(gjson.Get(r.c.GetHeader(openAIWSTurnMetadataHeader), "window_id").Str)
	}
	state.pendingIdentity = openAIWSBridgeFrameIdentity(r.c, source)
	if proof := state.switchProof; proof != nil {
		return r.verifySwitchLocked(ctx, account, source, payload, mode, proof)
	}
	previous := gjson.GetBytes(source, "previous_response_id").Str
	if previous == "" || gjson.GetBytes(payload, "previous_response_id").Exists() || !r.sameParentLocked(account, source) {
		return source, nil
	}
	var root []byte
	switch proof := state.replay; {
	case r.newWindowLocked(source) && openAIWSIndependentWindow(source):
		root = RemovePreviousResponseIDFromBody(source)
	case proof != nil && proof.mode == mode && proof.frame == sha256.Sum256(source) && proof.anchor == r.completedBridge:
		root = proof.root
	default:
		return source, nil
	}
	scope := openAIAgentRecoveryFromContext(ctx)
	if scope == nil || openAIWSBridgeAnchor(scope, account, previous) != r.completedBridge || !openAIEncryptedJSONUnambiguous(payload) {
		return nil, openAIWSWireRefusal(ctx, "ws_projection_integrity", source, payload)
	}
	if err := r.service.checkOpenAIAgentRecoveryAccount(ctx, account); err != nil {
		return nil, err
	}
	if scope.previousResponseID == "" {
		owner, err := r.service.getOpenAIWSStateStore().GetResponseAccount(ctx, scope.groupID, previous)
		if err != nil || owner != account.ID {
			return nil, openAIAgentRecoveryError("owner_unavailable")
		}
	}
	if account.UsesOpenAICodexProtocol() && gjson.GetBytes(root, "input").Type == gjson.String && gjson.GetBytes(payload, "input").IsArray() {
		converted, _, err := normalizeOpenAIWSCodexStringInput(root)
		if err != nil {
			return nil, err
		}
		root = converted
	}
	expected := openAIAgentRecoveryInputDigest(root)
	if expected == ([32]byte{}) || expected != openAIAgentRecoveryInputDigest(payload) {
		return nil, openAIWSWireRefusal(ctx, "ws_projection_integrity", source, payload)
	}
	return root, nil
}

// Native connections normally need only a response pointer. Keep the full
// terminal output for an eligible same-account reconnect, within the existing
// replay bound. Missing/incomplete output never becomes an affirmative proof.
func openAIWSCompleteReplayOutput(collector *openAIWSToolCallReplayCollector, message []byte, input []json.RawMessage) ([]json.RawMessage, bool) {
	if collector.overflow || !openAIAgentCompletedResponse(message, true) || !gjson.GetBytes(message, "response.output").IsArray() {
		return nil, false
	}
	items := collector.finalItems
	if items == nil {
		items = collector.AllItems()
	}
	if ResponsesWSBridgeReplayItemsBytes(input)+ResponsesWSBridgeReplayItemsBytes(items) > ResponsesWSBridgeHistoryLimit {
		return nil, false
	}
	for _, item := range items {
		if !openAIWSHTTPBridgeCompletedItem(gjson.ParseBytes(item)) {
			return nil, false
		}
	}
	return items, true
}
