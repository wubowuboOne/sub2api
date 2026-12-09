package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func dotTestAccount(enabled bool) *Account {
	return &Account{
		ID: 73, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 1,
		Credentials: map[string]any{
			"access_token":  "synthetic-oauth-token",
			"model_mapping": map[string]any{"claude-opus-5-5": "gpt-6.1-sol"},
		},
		Extra: map[string]any{"openai_dot_bridge": enabled},
	}
}

func dotTestService(server *httptest.Server) *OpenAIGatewayService {
	client := server.Client()
	client.Transport = &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
		},
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &OpenAIGatewayService{
		cfg:             &config.Config{},
		dotBridgeSender: client,
		httpUpstream:    &httpUpstreamStub{resp: openAICompatSSECompletedResponse("resp_native", "gpt-6.1-sol")},
	}
}

func TestOpenAIDotBridgeMessages(t *testing.T) {
	requests := make(chan []byte, 4)
	dot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != openAIDotBridgePath || r.Header.Get("X-Dot-Bridge-Token") != "" ||
			r.Header.Get("X-Sub2API-Upstream-Token") != "synthetic-oauth-token" || r.Header.Get("X-Sub2API-Session-Scope") != "73:19" {
			t.Error("incorrect sidecar path, credentials, or scope")
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		requests <- body
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_dot\",\"model\":\"gpt-6.1-sol\"}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\"dot reply\"}\n\n")
		resp := openAICompatSSECompletedResponse("resp_dot", "gpt-6.1-sol")
		defer resp.Body.Close()
		_, _ = io.Copy(w, resp.Body)
	}))
	defer dot.Close()
	svc := dotTestService(dot)
	history, _ := continuationHTTPLongHistory(t, "second request")
	var conversation struct{ Messages json.RawMessage }
	require.NoError(t, json.Unmarshal(history, &conversation))
	for _, tc := range []struct {
		name    string
		enabled bool
		stream  bool
	}{
		{name: "off"},
		{name: "on buffered", enabled: true},
		{name: "on streaming", enabled: true, stream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"model":"claude-opus-5-5","max_tokens":1024,"stream":%t,"system":"Keep this system instruction","messages":%s}`, tc.stream, conversation.Messages))
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
			c.Set("api_key", &APIKey{ID: 19})
			result, err := svc.ForwardAsAnthropic(c.Request.Context(), c, dotTestAccount(tc.enabled), body, "", "")
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, "gpt-6.1-sol", result.UpstreamModel)
			if !tc.enabled {
				require.Equal(t, "resp_native", result.ResponseID)
				require.Empty(t, requests)
				return
			}
			require.Equal(t, "resp_dot", result.ResponseID)
			require.Len(t, requests, 1)
			forwarded := <-requests
			require.Equal(t, "gpt-6.1-sol", gjson.GetBytes(forwarded, "model").String())
			require.True(t, gjson.GetBytes(forwarded, "stream").Bool())
			require.False(t, gjson.GetBytes(forwarded, "previous_response_id").Exists())
			for _, fragment := range []string{"Keep this system instruction", "early-key-fact", "call_early_a", "early-result-alpha", "second request"} {
				require.Contains(t, string(forwarded), fragment)
			}
			if tc.stream {
				require.Contains(t, w.Body.String(), "event: content_block_delta")
				require.Contains(t, w.Body.String(), "dot reply")
			} else {
				require.Equal(t, "claude-opus-5-5", gjson.Get(w.Body.String(), "model").String())
			}
		})
	}
}

func TestOpenAIDotBridgeMessagesFailureAndCancel(t *testing.T) {
	for _, mode := range []string{"HTTP error", "redirect", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			var requests atomic.Int32
			arrived := make(chan struct{})
			cancelled := make(chan struct{})
			dot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) != 1 {
					http.Error(w, "unexpected replay", http.StatusInternalServerError)
					return
				}
				switch mode {
				case "HTTP error":
					w.WriteHeader(http.StatusServiceUnavailable)
					fmt.Fprint(w, `{"error":{"type":"server_error","message":"temporary Dot failure"}}`)
				case "redirect":
					http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
				case "cancel":
					_, _ = io.Copy(io.Discard, r.Body)
					close(arrived)
					<-r.Context().Done()
					close(cancelled)
				}
			}))
			defer dot.Close()
			svc := dotTestService(dot)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if mode == "cancel" {
				go func() {
					select {
					case <-arrived:
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			body := []byte(`{"model":"claude-opus-5-5","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)
			_, err := svc.ForwardAsAnthropic(ctx, c, dotTestAccount(true), body, "", "")
			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.NotErrorAs(t, err, &failover)
			require.True(t, IsResponseCommitted(c))
			require.EqualValues(t, 1, requests.Load())
			if mode == "cancel" {
				select {
				case <-cancelled:
				case <-time.After(time.Second):
					t.Fatal("sidecar request did not receive cancellation")
				}
			} else if mode == "HTTP error" {
				require.Equal(t, http.StatusServiceUnavailable, w.Code)
				require.Contains(t, w.Body.String(), "temporary Dot failure")
			} else {
				require.Equal(t, http.StatusBadGateway, w.Code)
			}
		})
	}
}

func TestOpenAIDotBridgeCompactRouting(t *testing.T) {
	for _, tc := range []struct {
		name        string
		fast, ultra bool
		tier        string
	}{
		{"client", false, false, "flex"},
		{"group fast", true, false, "priority"},
		{"group ultrafast", false, true, "ultrafast"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var captured []byte
			dot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, openAIDotBridgePath+"/compact", r.URL.Path)
				var err error
				captured, err = io.ReadAll(r.Body)
				require.NoError(t, err)
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"id":"resp_compact_fixture","object":"response.compaction","model":"gpt-6.1-sol","output":[{"type":"compaction","id":"cmp_fixture","encrypted_content":"dot-summary-v1:QUxQSEE"}],"usage":{"input_tokens":123,"output_tokens":12,"total_tokens":135}}`)
			}))
			defer dot.Close()
			svc := dotTestService(dot)
			account := dotTestAccount(true)
			// Compact-only maps must not replace the corresponding normal model for Dot.
			account.Credentials["compact_model_mapping"] = map[string]any{"claude-opus-5-5": "gpt-6-luna"}
			body := []byte(`{"model":"claude-opus-5-5","input":[{"role":"user","content":"EARLY_ALPHA"}],"reasoning":{"effort":"low"},"service_tier":"flex","stream":true}`)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", bytes.NewReader(body))
			c.Set("api_key", &APIKey{ID: 19})
			ctx := context.WithValue(c.Request.Context(), ctxkey.Group, &Group{
				ID: 7, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true,
				ForceOpenAIFast: tc.fast, ForceOpenAIUltrafast: tc.ultra,
			})
			c.Request = c.Request.WithContext(ctx)
			result, err := svc.Forward(ctx, c, account, body)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, "gpt-6.1-sol", gjson.GetBytes(captured, "model").String())
			require.Equal(t, tc.tier, gjson.GetBytes(captured, "service_tier").String())
			require.Equal(t, "low", gjson.GetBytes(captured, "reasoning.effort").String())
			require.Contains(t, string(captured), "EARLY_ALPHA")
			require.Equal(t, "response.compaction", gjson.Get(w.Body.String(), "object").String())
			require.Equal(t, "dot-summary-v1:QUxQSEE", gjson.Get(w.Body.String(), "output.0.encrypted_content").String())
			require.Equal(t, 123, result.Usage.InputTokens)
			require.Equal(t, 12, result.Usage.OutputTokens)
			require.False(t, result.Stream)
			require.NotNil(t, result.ReasoningEffort)
			require.Equal(t, "low", *result.ReasoningEffort)
		})
	}
}

func TestOpenAIDotBridgeRejectsUnknownSubpath(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/unknown", nil)
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	_, err := svc.Forward(c.Request.Context(), c, dotTestAccount(true), []byte(`{"model":"gpt-6.1-sol","input":"hi"}`))
	require.Error(t, err)
}

func TestOpenAIDotBridgeCompactAccountCapabilityAndProbe(t *testing.T) {
	account := dotTestAccount(true)
	account.Extra["openai_compact_supported"] = false
	supported, known := account.OpenAICompactSupportKnown()
	require.True(t, known)
	require.True(t, supported, "Dot summary emulation is independent of stale native compact capability")
	require.Equal(t, 2, openAICompactSupportTier(account))
	account.Extra["openai_compact_mode"] = OpenAICompactModeForceOff
	require.False(t, account.AllowsOpenAICompact(), "explicit compact disable remains authoritative")
	delete(account.Extra, "openai_compact_mode")

	var called bool
	dot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		require.Equal(t, openAIDotBridgePath+"/compact", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"resp_compact_admin","object":"response.compaction","output":[{"type":"compaction","encrypted_content":"dot-summary-v1:QUxQSEE"}],"usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14}}`)
	}))
	defer dot.Close()
	svc := &AccountTestService{openaiGatewayService: dotTestService(dot)}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/73/test", nil)
	require.NoError(t, svc.testDotCompactConnection(c, account, "gpt-6.1-sol", "Remember ALPHA"))
	require.True(t, called)
	require.Contains(t, w.Body.String(), `"type":"test_complete"`)
	require.Contains(t, w.Body.String(), `"success":true`)
}
