package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOwnerCompatibilityDefaultForwardsToAvailableDot(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0600))
	t.Setenv("CONFIG_FILE", path)
	t.Setenv("DATA_DIR", "")
	t.Setenv("JWT_SECRET", strings.Repeat("x", 32))
	t.Setenv("GATEWAY_OPENAI_LEGACY_COMPATIBILITY_MODE", "")
	cfg, err := config.Load()
	require.NoError(t, err)
	enabled := cfg.OpenAILegacyCompatibilityEnabled()
	var captured []byte
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured, err = io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, "/internal/v1/responses", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"id": "resp_compat_ok", "object": "response", "status": "completed", "model": "gpt-6-astra", "output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": "CONTINUED"}}}}, "usage": map[string]int{"input_tokens": 2, "output_tokens": 1}})
	}))
	defer worker.Close()
	s := dotTestService(worker)
	s.cfg = cfg
	cfg.Gateway.OpenAILegacyCompatibilityMode = false
	original := &Account{ID: 72, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "fixture"}}
	issue715LearnRoute(t, s, original, issue715OpaqueBody)
	cfg.Gateway.OpenAILegacyCompatibilityMode = enabled
	a := dotTestAccount(true)
	group := int64(715)
	a.GroupIDs = []int64{group}
	a.Credentials["model_mapping"] = map[string]any{"gpt-6-astra": "gpt-6-astra"}
	s.accountRepo = schedulerTestOpenAIAccountRepo{accounts: []Account{*a}}
	s.concurrencyService = NewConcurrencyService(schedulerTestConcurrencyCache{acquireResults: map[int64]bool{a.ID: true}})
	s.rateLimitService = newOpenAIAdvancedSchedulerRateLimitService("true")
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(issue715OpaqueBody), &payload))
	input := payload["input"].([]any)
	input = append(input, map[string]any{"type": "function_call", "call_id": "call_kept", "name": "read", "arguments": "{}"},
		map[string]any{"type": "function_call_output", "call_id": "call_kept", "output": "already-done"},
		map[string]any{"role": "user", "content": "CONTINUE_CURRENT_INPUT"})
	payload["input"] = input
	body, err := json.Marshal(payload)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(body))
	c.Set("api_key", &APIKey{ID: 715, UserID: 27, GroupID: &group, AllowLongContext: true})
	SetOpenAIHTTPResponseOwner(c, 27, 715)
	ctx := s.WithOpenAIAgentMessageRecovery(context.Background(), c, body, "fixture-session", "gpt-6-astra")
	c.Request = c.Request.WithContext(ctx)
	sel, _, err := s.SelectAccountWithSchedulerForCapability(ctx, &group, "", "fixture-session", "gpt-6-astra", nil, OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityResponses, false, false, true, PlatformOpenAI)
	if err != nil {
		t.Logf("OBSERVED default_compat=%t active=true refusal=%s", enabled, err)
	}
	require.NoError(t, err)
	require.NotNil(t, sel)
	require.EqualValues(t, 73, sel.Account.ID)
	if sel.ReleaseFunc != nil {
		defer sel.ReleaseFunc()
	}
	_, err = s.Forward(ctx, c, sel.Account, body)
	require.NoError(t, err)
	require.Equal(t, 200, w.Code)
	require.JSONEq(t, gjson.GetBytes(body, "input").Raw, gjson.GetBytes(captured, "input").Raw)
	require.Contains(t, string(captured), "already-done")
	require.Contains(t, string(captured), "CONTINUE_CURRENT_INPUT")
	t.Logf("OBSERVED default_compat=%t active=true old_owner=72 selected=73 dot=true HTTP=%d input=preserved", enabled, w.Code)
	require.True(t, enabled)
}
