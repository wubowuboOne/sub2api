//go:build unit

package handler

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/testutil"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const codexContinuationFirst = `{"type":"response.create","model":"gpt-6.3-astra","reasoning":{"effort":"high"},"stream":true,"store":false,"client_metadata":{"x-codex-window-id":"window-A"},"instructions":"Start task","input":[{"type":"message","role":"user","content":"ORIGINAL_3607467"}]}`

func codexContinuationHarness(t *testing.T, address, kind, mode string, legacy bool) (*openAIWSPassthroughHandlerHarness, http.Header) {
	t.Helper()
	target, err := url.Parse(address)
	require.NoError(t, err)
	headers := http.Header{"Session_id": {"fixture-914"}, "Thread-Id": {"fixture-914"}}
	h := newOpenAIWSPassthroughHandlerHarnessWithKey(t, address, headers, issue892Settings(), nil, func(k *service.APIKey) { k.AllowLongContext = true }, func(a *service.Account, cfg *config.Config, up *service.HTTPUpstream, _ *service.AccountRepository) {
		a.Type = kind
		a.Credentials = map[string]any{"api_key": "fixture-ws-one", "access_token": "fixture-ws-one", "base_url": address, "chatgpt_account_id": "fixture914"}
		a.Extra["openai_apikey_responses_websockets_v2_mode"] = mode
		a.Extra["openai_oauth_responses_websockets_v2_enabled"] = true
		a.Extra["openai_oauth_responses_websockets_v2_mode"] = mode
		a.Extra["openai_request_timezone"] = "America/Los_Angeles"
		a.Extra["codex_fingerprint_mode"] = "off"
		cfg.Gateway.OpenAIWS.OAuthEnabled = true
		cfg.Gateway.OpenAIWS.IngressInterTurnIdleTimeoutSeconds = 15
		issue914Policy(t, cfg, legacy)
		*up = &issue842Transport{HTTPUpstream: testutil.NewRealHTTPUpstream(cfg), target: target}
	})
	if kind == service.AccountTypeOAuth {
		require.NoError(t, service.RouteIssue842OAuthSocketsToLoopbackForTest(h.handler.gatewayService, address))
	}
	return h, headers
}

func TestCodexWSContinuationMatrix(t *testing.T) {
	for _, kind := range []string{service.AccountTypeOAuth, service.AccountTypeAPIKey} {
		for _, mode := range []string{service.OpenAIWSIngressModeCtxPool, service.OpenAIWSIngressModeHTTPBridge, service.OpenAIWSIngressModePassthrough} {
			for _, change := range []string{"full_instructions", "fresh_window", "checkpoint_window", "normal", "instructions", "window", "checkpoint_window_previous"} {
				for _, legacy := range []bool{false, true} {
					if legacy && (mode != service.OpenAIWSIngressModeHTTPBridge || (change != "normal" && change != "instructions")) {
						continue
					}
					name := fmt.Sprintf("%s/%s/%s/legacy=%t", kind, mode, change, legacy)
					t.Run(name, func(t *testing.T) {
						u := &issue805Oracle{}
						server := u.server(t)
						h, headers := codexContinuationHarness(t, server.URL, kind, mode, legacy)
						body := codexContinuationFirst
						issue715WSSend(t, h.clientConn, body)
						first := issue715WSRead(t, h.clientConn)
						require.Equal(t, "response.completed", gjson.GetBytes(first, "type").Str, string(first))
						body, err := sjson.Set(body, "previous_response_id", gjson.GetBytes(first, "response.id").Str)
						require.NoError(t, err)
						body, err = sjson.Set(body, "input.0.content", "NEXT_3607467")
						require.NoError(t, err)
						switch change {
						case "instructions":
							body, err = sjson.Set(body, "instructions", "Continue task")
						case "window":
							body, err = sjson.Set(body, "client_metadata.x-codex-window-id", "window-B")
						case "full_instructions":
							body, err = sjson.Delete(body, "previous_response_id")
							require.NoError(t, err)
							body, err = sjson.Set(body, "instructions", "Continue task")
							require.NoError(t, err)
							body, err = sjson.SetRaw(body, "input", `[{"type":"message","role":"user","content":"ORIGINAL_3607467"},`+issue715Agent+`,{"type":"message","role":"user","content":"NEXT_3607467"}]`)
						case "fresh_window", "checkpoint_window", "checkpoint_window_previous":
							if change != "checkpoint_window_previous" {
								body, err = sjson.Delete(body, "previous_response_id")
							}
							require.NoError(t, err)
							body, err = sjson.Set(body, "client_metadata.x-codex-window-id", "window-B")
							if strings.HasPrefix(change, "checkpoint_window") {
								require.NoError(t, err)
								body, err = sjson.SetRaw(body, "input", `[{"type":"compaction","encrypted_content":"fixture-opaque-checkpoint"},{"type":"message","role":"user","content":"NEXT_3607467"}]`)
							}
						}
						require.NoError(t, err)
						issue715WSSend(t, h.clientConn, body)
						answer := issue715WSRead(t, h.clientConn)
						issue600Finish(t, h, headers)
						u.mu.Lock()
						defer u.mu.Unlock()
						var wire string
						if len(u.frames) > 1 {
							wire = string(u.frames[1])
						}
						event, code := gjson.GetBytes(answer, "type").Str, gjson.GetBytes(answer, "error.code").Str
						previous := gjson.Get(wire, "previous_response_id").Str != ""
						old, next, output := strings.Count(wire, "ORIGINAL_3607467"), strings.Count(wire, "NEXT_3607467"), strings.Count(wire, "fixture-task-reference-715")
						t.Logf("RESULT %s event=%s code=%s writes=%d prev=%t orig=%d output=%d new=%d", name, event, code, len(u.frames), previous, old, output, next)
						require.Equal(t, "response.completed", event, code)
						require.Len(t, u.frames, 2)
						require.Equal(t, 1, next)
						if strings.Contains(change, "instructions") {
							require.Equal(t, "Continue task", gjson.Get(wire, "instructions").String())
						}
						switch {
						case strings.Contains(change, "window"):
							require.False(t, previous)
							require.Zero(t, old)
							require.Zero(t, output)
							if strings.HasPrefix(change, "checkpoint_window") {
								require.Equal(t, 1, strings.Count(wire, "fixture-opaque-checkpoint"))
							}
						case mode == service.OpenAIWSIngressModeHTTPBridge || change == "full_instructions":
							require.False(t, previous)
							require.Equal(t, 1, old)
							require.Equal(t, 1, output)
							require.Equal(t, 3, len(gjson.Get(wire, "input").Array()))
							require.Equal(t, "agent_message", gjson.Get(wire, "input.1.type").Str)
						default:
							require.Equal(t, gjson.GetBytes(first, "response.id").Str, gjson.Get(wire, "previous_response_id").Str)
							require.Zero(t, old)
							require.Zero(t, output)
						}
					})
				}
			}
		}
	}
}
