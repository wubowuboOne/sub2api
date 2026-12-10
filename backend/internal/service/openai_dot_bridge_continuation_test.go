package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func dotHTTPContinuationContext(t *testing.T, s *OpenAIGatewayService, a *Account, previous string) (context.Context, *gin.Context, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"model": "gpt-6.1-sol", "previous_response_id": previous, "input": "NEXT_DOT_718"})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(body))
	group := int64(8217)
	c.Set("api_key", &APIKey{ID: 19, UserID: 27, GroupID: &group, AllowLongContext: true})
	SetOpenAIHTTPResponseOwner(c, 27, 19)
	if previous != "" {
		require.NoError(t, s.getOpenAIWSStateStore().BindResponseAccount(c.Request.Context(), group, previous, a.ID, time.Minute))
		require.NoError(t, s.BindOpenAIHTTPResponseOwner(c.Request.Context(), group, previous, 27, 19))
	}
	ctx := s.WithOpenAIAgentMessageRecovery(c.Request.Context(), c, body, "dot-http-session", "gpt-6.1-sol")
	c.Request = c.Request.WithContext(ctx)
	return ctx, c, body
}

func TestDotHTTPPreviousResponseCapability(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(map[bool]string{true: "dot", false: "native_oauth"}[enabled], func(t *testing.T) {
			s := &OpenAIGatewayService{}
			a := dotTestAccount(enabled)
			ctx, _, _ := dotHTTPContinuationContext(t, s, a, "resp_owned")
			err := s.checkOpenAIAgentRecoveryAccount(ctx, a)
			if enabled {
				require.NoError(t, err)
			} else {
				var e *OpenAIAgentRecoveryError
				require.ErrorAs(t, err, &e)
				require.Equal(t, "http_previous_response_unsupported", e.Reason)
			}
			t.Logf("CAPABILITY dot=%t admitted=%t", enabled, err == nil)
		})
	}
}

func TestDotHTTPPreviousResponseCooldownCapability(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(map[bool]string{true: "dot", false: "native_oauth"}[enabled], func(t *testing.T) {
			s := &OpenAIGatewayService{}
			a := dotTestAccount(enabled)
			ctx, _, _ := dotHTTPContinuationContext(t, s, a, "resp_owned")
			r := openAIAgentRecoveryFromContext(ctx)
			r.owner = &openAIAgentRecoveryBinding{accountID: a.ID, config: openAIAgentRecoveryConfig(a, "gpt-6.1-sol")}
			s.accountRepo = schedulerTestOpenAIAccountRepo{accounts: []Account{*a}}
			scheduler := &defaultOpenAIAccountScheduler{service: s}
			err := scheduler.checkOpenAIAgentRecoveryCooldown(ctx, OpenAIAccountScheduleRequest{PreviousResponseID: "resp_owned"}, r)
			if enabled {
				require.NoError(t, err)
			} else {
				var e *OpenAIAgentRecoveryError
				require.ErrorAs(t, err, &e)
				require.Equal(t, "http_previous_response_unsupported", e.Reason)
			}
			t.Logf("COOLDOWN dot=%t admitted=%t", enabled, err == nil)
		})
	}
}

func TestDotHTTPPreviousResponseKeepsOwnerAndAuthorization(t *testing.T) {
	s := &OpenAIGatewayService{}
	a := dotTestAccount(true)
	ctx, _, _ := dotHTTPContinuationContext(t, s, a, "resp_owned")
	other := dotTestAccount(true)
	other.ID++
	require.Error(t, s.checkOpenAIAgentRecoveryAccount(ctx, other))
	owned, err := s.ValidateOpenAIHTTPResponseOwner(ctx, 8217, "resp_owned", 28, 19)
	require.NoError(t, err)
	require.False(t, owned, "another user cannot continue this response")
	owned, err = s.ValidateOpenAIHTTPResponseOwner(ctx, 8218, "resp_owned", 27, 19)
	require.NoError(t, err)
	require.False(t, owned, "another group cannot continue this response")
	require.NoError(t, s.getOpenAIWSStateStore().BindResponseAccount(ctx, 8217, "resp_owned", other.ID, time.Minute))
	require.Error(t, s.checkOpenAIAgentRecoveryAccount(ctx, a), "a replaced producer must not bypass ownership")
}

func TestDotHTTPPreviousResponseSchedulerForward(t *testing.T) {
	calls := make(chan []byte, 2)
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, "/internal/v1/responses", r.URL.Path)
		require.Equal(t, "73:19", r.Header.Get("X-Sub2API-Session-Scope"))
		calls <- b
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"id": "resp_dot_next", "object": "response", "status": "completed", "model": "gpt-6.1-sol", "output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": "DOT_CONTINUED"}}}}, "usage": map[string]int{"input_tokens": 1, "output_tokens": 1}})
	}))
	defer worker.Close()
	s := dotTestService(worker)
	a := dotTestAccount(true)
	group := int64(8217)
	a.GroupIDs = []int64{group}
	a.Credentials["model_mapping"] = map[string]any{"gpt-6.1-sol": "gpt-6.1-sol"}
	s.accountRepo = schedulerTestOpenAIAccountRepo{accounts: []Account{*a}}
	s.cache = &schedulerTestGatewayCache{sessionBindings: map[string]int64{}}
	s.concurrencyService = NewConcurrencyService(schedulerTestConcurrencyCache{acquireResults: map[int64]bool{a.ID: true}})
	s.rateLimitService = newOpenAIAdvancedSchedulerRateLimitService("true")
	ctx, c, body := dotHTTPContinuationContext(t, s, a, "resp_owned")
	sel, _, err := s.SelectAccountWithSchedulerForCapability(WithOpenAIConnectionCapabilityForRequest(ctx, c), &group, "resp_owned", "dot-http-session", "gpt-6.1-sol", nil, OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityResponses, false, false, true, PlatformOpenAI)
	require.NoError(t, err)
	require.NotNil(t, sel)
	require.Equal(t, a.ID, sel.Account.ID)
	require.True(t, sel.Acquired)
	require.Nil(t, sel.WaitPlan)
	if sel.ReleaseFunc != nil {
		defer sel.ReleaseFunc()
	}
	result, err := s.Forward(ctx, c, sel.Account, body)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, http.StatusOK, c.Writer.Status())
	select {
	case sent := <-calls:
		require.Equal(t, "resp_owned", gjson.GetBytes(sent, "previous_response_id").String())
		require.Equal(t, "NEXT_DOT_718", gjson.GetBytes(sent, "input").String())
	default:
		t.Fatal("continuation never reached Dot")
	}
	t.Log("FORWARD account=73 dot=true HTTP=200 pointer=preserved RPC=1 wait=false")
}

func TestDotMissingResponseOwnerPassesUnchanged(t *testing.T) {
	calls := make(chan []byte, 1)
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		calls <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"id\":\"resp_dot_next\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"gpt-6.1-sol\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}"))
	}))
	defer worker.Close()

	s := dotTestService(worker)
	a := dotTestAccount(true)
	group := int64(8217)
	a.GroupIDs = []int64{group}
	a.Credentials["model_mapping"] = map[string]any{"gpt-6.1-sol": "gpt-6.1-sol"}
	s.accountRepo = schedulerTestOpenAIAccountRepo{accounts: []Account{*a}}
	s.cache = &schedulerTestGatewayCache{}
	s.concurrencyService = NewConcurrencyService(schedulerTestConcurrencyCache{acquireResults: map[int64]bool{a.ID: true}})
	s.rateLimitService = newOpenAIAdvancedSchedulerRateLimitService("true")

	body, err := json.Marshal(map[string]any{
		"model":                "gpt-6.1-sol",
		"previous_response_id": "resp_missing_index",
		"input":                []any{map[string]any{"type": "agent_message", "encrypted_content": "opaque-fixture"}},
		"instructions":         "",
		"prompt_cache_key":     "",
		"metadata":             map[string]any{"keep": ""},
	})
	require.NoError(t, err)
	prepared, err := s.PrepareOpenAIAgentReplayBody(body)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set("api_key", &APIKey{ID: 19, UserID: 27, GroupID: &group, AllowLongContext: true})
	SetOpenAIHTTPResponseOwner(c, 27, 19)
	ctx := s.WithOpenAIAgentMessageRecovery(context.Background(), c, prepared, "dot-http-session", "gpt-6.1-sol")
	c.Request = c.Request.WithContext(ctx)
	require.NoError(t, s.bindOpenAIStickySessionDuringSelection(ctx, &group, "dot-http-session", a.ID))

	sel, _, err := s.SelectAccountWithSchedulerForCapability(
		WithOpenAIConnectionCapabilityForRequest(ctx, c), &group, "resp_missing_index",
		"dot-http-session", "gpt-6.1-sol", nil, OpenAIUpstreamTransportAny,
		OpenAIEndpointCapabilityResponses, false, false, true, PlatformOpenAI,
	)
	if err != nil {
		t.Logf("OBSERVED=local_refusal error=%q upstream_calls=0", err.Error())
		require.NoError(t, err)
	}
	require.NotNil(t, sel)
	if sel.ReleaseFunc != nil {
		defer sel.ReleaseFunc()
	}
	_, err = s.Forward(ctx, c, sel.Account, prepared)
	require.NoError(t, err)
	sent := <-calls
	require.Equal(t, prepared, sent)
	require.True(t, gjson.GetBytes(sent, "input").Exists())
	require.Equal(t, "opaque-fixture", gjson.GetBytes(sent, "input.0.encrypted_content").String())
	require.True(t, gjson.GetBytes(sent, "instructions").Exists())
	require.Equal(t, "", gjson.GetBytes(sent, "instructions").String())
	require.True(t, gjson.GetBytes(sent, "prompt_cache_key").Exists())
	require.Equal(t, "", gjson.GetBytes(sent, "prompt_cache_key").String())
	t.Logf("OBSERVED=Dot_forward account=%d upstream_calls=1 body_byte_identical=true encrypted_history=preserved empty_instructions=preserved empty_prompt_cache_key=preserved", sel.Account.ID)
}

func TestDotMissingResponseOwnerPassesUnchangedWithoutStickyBinding(t *testing.T) {
	calls := make(chan []byte, 1)
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		calls <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"id\":\"resp_dot_next\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"gpt-6.1-sol\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}"))
	}))
	defer worker.Close()

	s := dotTestService(worker)
	a := dotTestAccount(true)
	group := int64(8217)
	a.GroupIDs = []int64{group}
	a.Credentials["model_mapping"] = map[string]any{"gpt-6.1-sol": "gpt-6.1-sol"}
	s.accountRepo = schedulerTestOpenAIAccountRepo{accounts: []Account{*a}}
	s.cache = &schedulerTestGatewayCache{}
	s.concurrencyService = NewConcurrencyService(schedulerTestConcurrencyCache{acquireResults: map[int64]bool{a.ID: true}})
	s.rateLimitService = newOpenAIAdvancedSchedulerRateLimitService("true")

	body, err := json.Marshal(map[string]any{
		"model":                "gpt-6.1-sol",
		"previous_response_id": "resp_missing_index",
		"input":                []any{map[string]any{"type": "agent_message", "encrypted_content": "opaque-fixture"}},
		"instructions":         "",
		"prompt_cache_key":     "",
		"metadata":             map[string]any{"keep": ""},
	})
	require.NoError(t, err)
	prepared, err := s.PrepareOpenAIAgentReplayBody(body)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set("api_key", &APIKey{ID: 19, UserID: 27, GroupID: &group, AllowLongContext: true})
	SetOpenAIHTTPResponseOwner(c, 27, 19)
	ctx := s.WithOpenAIAgentMessageRecovery(context.Background(), c, prepared, "dot-http-session", "gpt-6.1-sol")
	c.Request = c.Request.WithContext(ctx)

	sel, _, err := s.SelectAccountWithSchedulerForCapability(
		WithOpenAIConnectionCapabilityForRequest(ctx, c), &group, "resp_missing_index",
		"dot-http-session", "gpt-6.1-sol", nil, OpenAIUpstreamTransportAny,
		OpenAIEndpointCapabilityResponses, false, false, true, PlatformOpenAI,
	)
	if err != nil {
		t.Logf("OBSERVED=local_refusal error=%q upstream_calls=0", err.Error())
		require.NoError(t, err)
	}
	require.NotNil(t, sel)
	if sel.ReleaseFunc != nil {
		defer sel.ReleaseFunc()
	}
	_, err = s.Forward(ctx, c, sel.Account, prepared)
	require.NoError(t, err)
	sent := <-calls
	require.Equal(t, prepared, sent)
	require.True(t, gjson.GetBytes(sent, "input").Exists())
	require.Equal(t, "opaque-fixture", gjson.GetBytes(sent, "input.0.encrypted_content").String())
	require.True(t, gjson.GetBytes(sent, "instructions").Exists())
	require.Equal(t, "", gjson.GetBytes(sent, "instructions").String())
	require.True(t, gjson.GetBytes(sent, "prompt_cache_key").Exists())
	require.Equal(t, "", gjson.GetBytes(sent, "prompt_cache_key").String())
	t.Logf("OBSERVED=Dot_forward account=%d upstream_calls=1 body_byte_identical=true encrypted_history=preserved empty_instructions=preserved empty_prompt_cache_key=preserved", sel.Account.ID)
}

func (r schedulerTestOpenAIAccountRepo) ListByPlatform(_ context.Context, platform string) ([]Account, error) {
	var accounts []Account
	for _, account := range r.accounts {
		if account.Platform == platform {
			accounts = append(accounts, account)
		}
	}
	return accounts, nil
}

func TestDotUnavailableOwnerDoesNotUseEncryptedOwnerError(t *testing.T) {
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("paused Dot account must not reach upstream")
	}))
	defer worker.Close()
	s := dotTestService(worker)
	a := dotTestAccount(true)
	a.Schedulable = false
	group := int64(8217)
	a.GroupIDs = []int64{group}
	a.Credentials["model_mapping"] = map[string]any{"gpt-6.1-sol": "gpt-6.1-sol"}
	s.accountRepo = schedulerTestOpenAIAccountRepo{accounts: []Account{*a}}
	s.cache = &schedulerTestGatewayCache{}
	ctx, c, _ := dotHTTPContinuationContext(t, s, a, "resp_missing_index")
	// Remove the fixture response owner so routing has neither a sticky nor a pointer map.
	store := s.getOpenAIWSStateStore()
	require.NoError(t, store.DeleteResponseAccount(ctx, group, "resp_missing_index"))
	_, _, err := s.SelectAccountWithSchedulerForCapability(
		WithOpenAIConnectionCapabilityForRequest(ctx, c), &group, "resp_missing_index",
		"dot-http-session", "gpt-6.1-sol", nil, OpenAIUpstreamTransportAny,
		OpenAIEndpointCapabilityResponses, false, false, true, PlatformOpenAI,
	)
	require.Error(t, err)
	var recoveryErr *OpenAIAgentRecoveryError
	require.NotErrorAs(t, err, &recoveryErr)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)
	t.Logf("OBSERVED=dot_pool_unavailable error=%q upstream_calls=0", err.Error())
}
