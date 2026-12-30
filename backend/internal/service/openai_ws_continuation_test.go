//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const continuationFirst = `{"model":"gpt-6-astra","store":false,"client_metadata":{"x-codex-window-id":"one"},"input":[{"role":"user","content":"first"}]}`
const continuationNext = `{"model":"gpt-6-astra","store":false,"client_metadata":{"x-codex-window-id":"one"},"previous_response_id":"resp_first","input":[{"role":"user","content":"next"}]}`
const continuationReply = `{"type":"response.completed","response":{"status":"completed","id":"resp_first","output":[{"type":"message","role":"assistant","content":"answer"}]}}`

func TestOpenAIWSContinuationDeliveredOutput(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		complete  bool
	}{
		{"completed", continuationReply, true},
		{"incomplete", strings.ReplaceAll(continuationReply, "completed", "incomplete"), false},
		{"missing", `{"type":"response.completed","response":{"status":"completed","id":"resp_first"}}`, false},
		{"partial", strings.Replace(continuationReply, `"role":"assistant"`, `"role":"assistant","status":"in_progress"`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collector := &openAIWSToolCallReplayCollector{}
			collector.AddEvent(gjson.Get(tc.raw, "type").Str, []byte(tc.raw))
			history, complete := openAIWSCompleteReplayOutput(collector, []byte(tc.raw), nil)
			require.Equal(t, tc.complete, complete)
			if complete {
				require.Len(t, history, 1)
				require.JSONEq(t, gjson.Get(continuationReply, "response.output.0").Raw, string(history[0]))
			}
		})
	}
}

func continuationManager(t *testing.T, mode string, fail bool) (*openAIWSAgentRecovery, *Account) {
	t.Helper()
	cfg := &config.Config{}
	cfg.Gateway.DisableEncryptedAgentOwnerBinding = true
	r, _, a := issue715WSManager(t, &OpenAIGatewayService{cfg: cfg}, context.Background())
	t.Cleanup(r.abort)
	require.NoError(t, issue715WSBegin(t, r, a, continuationFirst, mode))
	err := r.write([]byte(continuationReply), func() error {
		if fail {
			return errors.New("fixture write failed")
		}
		return nil
	})
	if fail {
		require.Error(t, err)
	} else {
		require.NoError(t, err)
	}
	return r, a
}

func TestOpenAIWSContinuationReplay(t *testing.T) {
	for _, mode := range []string{"ctx_pool", "http_bridge"} {
		for _, change := range []string{"valid", "source", "lost_assistant", "lost_user", "wrong_account", "changed_owner", "reordered", "wrong_mode", "not_delivered", "different_parent", "changed_key"} {
			t.Run(mode+"/"+change, func(t *testing.T) {
				mode := mode
				r, a := continuationManager(t, mode, change == "not_delivered")
				source := []byte(continuationNext)
				prefix := []json.RawMessage{json.RawMessage(gjson.Get(continuationFirst, "input.0").Raw), json.RawMessage(gjson.Get(continuationReply, "response.output.0").Raw)}
				if change == "different_parent" {
					source = []byte(strings.Replace(continuationNext, "resp_first", "resp_other", 1))
				}
				staged := r.stageReplay(a, source, prefix, mode)
				require.Equal(t, change != "not_delivered" && change != "different_parent", staged)
				input := append(prefix, json.RawMessage(gjson.Get(continuationNext, "input.0").Raw))
				switch change {
				case "source":
					source = []byte(strings.Replace(continuationNext, "next", "substituted", 1))
				case "lost_assistant":
					input = []json.RawMessage{input[0], input[2]}
				case "lost_user":
					input = input[1:]
				case "wrong_account":
					a.ID++
				case "changed_owner":
					require.NoError(t, r.service.getOpenAIWSStateStore().BindResponseAccount(r.ctx, 715, "resp_first", 99, time.Hour))
				case "reordered":
					input[0], input[1] = input[1], input[0]
				case "wrong_mode":
					mode = "passthrough"
				case "changed_key":
					r.c.Set("api_key", &APIKey{ID: 717, GroupID: int64Ptr(715)})
				}
				wire, err := setOpenAIWSPayloadInputSequence(RemovePreviousResponseIDFromBody([]byte(continuationNext)), input, true)
				require.NoError(t, err)
				err = r.beginSocket(a, source, wire, "wss://native.example/v1/responses", http.Header{"Authorization": {"Bearer fixture"}}, mode)
				if change == "valid" {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
			})
		}
	}
}

func TestOpenAIWSContinuationWindow(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		independent bool
	}{
		{"message", `[{"role":"user","content":"fresh"}]`, true},
		{"text", `"fresh"`, true},
		{"checkpoint", `[{"type":"compaction","encrypted_content":"opaque"}]`, true},
		{"trigger", `[{"type":"compaction_trigger"}]`, false},
		{"empty", `[]`, false},
		{"reference", `[{"type":"item_reference","id":"msg_1"},{"role":"user","content":"continue"}]`, false},
		{"orphan", `[{"role":"user","content":"continue"},{"type":"function_call_output","call_id":"call_1","output":"done"}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, a := continuationManager(t, "passthrough", false)
			source, err := sjson.SetRaw(strings.Replace(continuationNext, `"one"`, `"two"`, 1), "input", tc.input)
			require.NoError(t, err)
			wire := r.passthroughWindow(a, []byte(source))
			require.Equal(t, !tc.independent, gjson.GetBytes(wire, "previous_response_id").Exists())
			require.JSONEq(t, tc.input, gjson.GetBytes(wire, "input").Raw)
			err = r.beginSocket(a, []byte(source), RemovePreviousResponseIDFromBody([]byte(source)), "wss://native.example/v1/responses", http.Header{"Authorization": {"Bearer fixture"}}, "passthrough")
			if !tc.independent {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NoError(t, r.write([]byte(strings.Replace(continuationReply, "resp_first", "resp_second", 1)), func() error { return nil }))
			third := []byte(strings.Replace(source, "resp_first", "resp_second", 1))
			require.Equal(t, third, r.passthroughWindow(a, third))
		})
	}
}

func TestOpenAIWSModelSwitchProjection(t *testing.T) {
	for _, change := range []string{"valid", "mapped", "changed_key", "changed_account", "changed_owner", "changed_route", "changed_adapter", "changed_source", "lost_history", "wrong_model", "reattached"} {
		t.Run(change, func(t *testing.T) {
			mode := "passthrough"
			r, a := continuationManager(t, mode, false)
			source := []byte(strings.Replace(continuationNext, "gpt-6-astra", "gpt-6-sol", 1))
			r.c.Request = r.c.Request.WithContext(WithOpenAIForwardModel(r.c.Request.Context(), "gpt-6-sol", false))
			wire, err := r.prepareTurn(a, source, openAIWSSwitchHistory{mode: mode})
			require.NoError(t, err)
			require.True(t, r.switchPrepared())
			require.False(t, gjson.GetBytes(wire, "previous_response_id").Exists())
			require.Len(t, gjson.GetBytes(wire, "input").Array(), 3)
			switch change {
			case "mapped":
				r.c.Request = r.c.Request.WithContext(WithOpenAIForwardModel(r.c.Request.Context(), "mapped-target", false))
				wire, err = sjson.SetBytes(wire, "model", "mapped-target")
			case "changed_key":
				r.c.Set("api_key", &APIKey{ID: 717, GroupID: int64Ptr(715)})
			case "changed_account":
				a.ID++
			case "changed_owner":
				err = r.service.getOpenAIWSStateStore().BindResponseAccount(r.ctx, 715, "resp_first", 99, time.Hour)
			case "changed_route":
				a.Credentials = map[string]any{"base_url": "https://changed.example/v1"}
			case "changed_adapter":
				mode = "ctx_pool"
			case "changed_source":
				source, err = sjson.SetBytes(source, "instructions", "substituted")
			case "lost_history":
				wire, err = sjson.DeleteBytes(wire, "input.1")
			case "wrong_model":
				wire, err = sjson.SetBytes(wire, "model", "wrong-target")
			case "reattached":
				wire, err = sjson.SetBytes(wire, "previous_response_id", "resp_first")
			}
			require.NoError(t, err)
			err = r.beginSocket(a, source, wire, "wss://native.example/v1/responses", http.Header{"Authorization": {"Bearer fixture"}}, mode)
			if change == "valid" || change == "mapped" {
				require.NoError(t, err)
				require.Equal(t, gjson.GetBytes(wire, "model").Str, r.request.model)
				require.Empty(t, r.request.previousResponseID)
			} else if change == "reattached" {
				require.NoError(t, err)
				require.Equal(t, "resp_first", r.request.previousResponseID)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestOpenAIWSModelSwitchHistoryBoundaries(t *testing.T) {
	for _, change := range []string{"not_delivered", "wrong_parent", "wrong_group_lane", "cancel", "conversation", "reference", "orphan", "different_mode", "session_model", "same_model", "checkpoint"} {
		t.Run(change, func(t *testing.T) {
			r, a := continuationManager(t, "passthrough", change == "not_delivered")
			prior := openAIWSSwitchHistory{mode: "passthrough"}
			body := strings.Replace(continuationNext, "gpt-6-astra", "gpt-6-sol", 1)
			var err error
			switch change {
			case "wrong_parent":
				body, err = sjson.Set(body, "previous_response_id", "resp_other")
			case "wrong_group_lane":
				r.continuation.identity.lane = "unrelated-lane"
			case "cancel":
				r.updateSocketHistory("response.cancel", []byte(`{"type":"response.cancel"}`))
			case "conversation":
				body, err = sjson.Set(body, "conversation", "conv_other")
			case "reference":
				body, err = sjson.SetRaw(body, "input.0", `{"type":"item_reference","id":"msg_1"}`)
			case "orphan":
				body, err = sjson.SetRaw(body, "input.0", `{"type":"function_call_output","call_id":"call_unknown","output":"ok"}`)
			case "different_mode":
				prior.mode = "ctx_pool"
			case "session_model":
				r.updateSocketHistory("session.update", []byte(`{"type":"session.update","session":{"model":"gpt-6-sol"}}`))
				SetOpenAIWSRecoveryClientModel(r.c, "gpt-6-sol")
				body, err = sjson.Delete(body, "model")
			case "same_model":
				body = continuationNext
			case "checkpoint":
				body, err = sjson.SetRaw(body, "input.0", `{"type":"compaction","encrypted_content":"fixture-checkpoint"}`)
			}
			require.NoError(t, err)
			wire, err := r.prepareTurn(a, []byte(body), prior)
			require.NoError(t, err)
			if change == "session_model" || change == "checkpoint" {
				require.True(t, r.switchPrepared())
				require.False(t, gjson.GetBytes(wire, "previous_response_id").Exists())
				require.Equal(t, change == "session_model", strings.Contains(string(wire), `"answer"`))
			} else {
				require.False(t, r.switchPrepared())
				require.JSONEq(t, body, string(wire))
			}
			r.abort()
			require.Zero(t, r.continuation.passthrough.budget.bytes)
		})
	}
}

func TestOpenAIWSModelSwitchKeepsRichResponsesExtensions(t *testing.T) {
	body := []byte(`{"model":"gpt-6-sol","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"keep"},{"type":"input_image","image_url":"data:image/png;base64,AA=="}]}],"tools":[{"type":"custom","name":"vendor_tool","vendor_extension":{"opaque":true}}],"x_client_extension":{"opaque_number":9007199254740993}}`)

	require.True(t, openAIWSModelSwitchSourceSelfContained(body))
	require.True(t, openAIWSIndependentWindow(body))

	r := &openAIWSAgentRecovery{}
	original := append([]byte(nil), body...)
	require.Equal(t, original, r.projectionFallbackLocked(body))
	require.True(t, r.continuation.projectionFallback)
	require.Nil(t, r.continuation.replay)
	require.Nil(t, r.continuation.switchProof)
}
