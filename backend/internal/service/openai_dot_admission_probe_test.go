package service

import (
	"context"
	"fmt"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDotProbeRechecksPausedAccountWithoutEnablingTraffic(t *testing.T) {
	for _, state := range []string{"scheduler_off", "rate_limit", "overload", "cooldown", "performance_pause", "ai_pause"} {
		t.Run(state, func(t *testing.T) {
			a := dotTestAccount(true)
			until := time.Now().Add(time.Hour)
			switch state {
			case "scheduler_off":
				a.Schedulable = false
			case "rate_limit":
				a.RateLimitResetAt = &until
			case "overload":
				a.OverloadUntil = &until
			case "cooldown":
				a.TempUnschedulableUntil = &until
			case "performance_pause":
				a.PerformancePaused = true
			}
			sends := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sends++
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"DOT_PROBE_OK\"}\n\n")
				fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_probe\",\"model\":\"gpt-6.2-sol\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"DOT_PROBE_OK\"}]}]}}\n\n")
			}))
			defer server.Close()
			gateway := dotTestService(server)
			gateway.cfg.Gateway.OpenAILegacyCompatibilityMode = true
			gateway.accountRepo = &aiOpsAdmissionRepo{turnAdmissionRepo: turnAdmissionRepo{account: a}, paused: state == "ai_pause"}
			svc := &AccountTestService{openaiGatewayService: gateway}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", "/api/v1/admin/accounts/73/test", nil)
			err := svc.testOpenAIAccountConnection(c, a, "gpt-6.2-sol", "hi", AccountTestModeDefault)
			fmt.Printf("DOT_PROBE state=%s sends=%d error=%v\n", state, sends, err)
			require.NoError(t, err)
			require.Equal(t, 1, sends)
			require.Contains(t, rec.Body.String(), "DOT_PROBE_OK")
			require.Contains(t, rec.Body.String(), "\"success\":true")
			normal, _ := gin.CreateTestContext(httptest.NewRecorder())
			body := []byte(`{"model":"gpt-6.2-sol","input":"hi"}`)
			normal.Request = httptest.NewRequest("POST", "/v1/responses", strings.NewReader(string(body)))
			_, err = gateway.Forward(context.Background(), normal, a, body)
			require.Error(t, err)
			require.Contains(t, err.Error(), "account_ineligible")
			require.Equal(t, 1, sends)
		})
	}
}

func TestDotProbeKeepsAccountAndCostGuards(t *testing.T) {
	for _, state := range []string{"disabled", "expired", "cost_hold"} {
		t.Run(state, func(t *testing.T) {
			a := dotTestAccount(true)
			switch state {
			case "disabled":
				a.Status = StatusDisabled
			case "expired":
				past := time.Now().Add(-time.Hour)
				a.ExpiresAt = &past
				a.AutoPauseOnExpired = true
			case "cost_hold":
				a.Extra[UpstreamCostGuardStateExtraKey] = map[string]any{"held": true}
			}
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("blocked account was sent") }))
			defer server.Close()
			gateway := dotTestService(server)
			gateway.accountRepo = &turnAdmissionRepo{account: a}
			svc := &AccountTestService{openaiGatewayService: gateway}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", "/api/v1/admin/accounts/73/test", nil)
			require.Error(t, svc.testOpenAIAccountConnection(c, a, "gpt-6.2-sol", "hi", AccountTestModeDefault))
		})
	}
}

func TestDotDoesNotRequireNativeCodexTicket(t *testing.T) {
	require.False(t, isOpenAICodexTicketAccount(dotTestAccount(true), "gpt-6.2-sol"))
	require.True(t, isOpenAICodexTicketAccount(dotTestAccount(false), "gpt-6.2-sol"))
}
