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
