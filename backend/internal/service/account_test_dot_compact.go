package service

import (
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

// Probe through the embedded worker, never through the native Codex compact RPC.
func (s *AccountTestService) testDotCompactConnection(c *gin.Context, account *Account, model, prompt string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		model = "gpt-6.1-sol"
	}
	s.sendEvent(c, TestEvent{Type: "test_start", Model: model})
	body, err := buildExcelBPSAccountTestBody(model, promptOrDefault(prompt))
	if err != nil {
		return s.sendErrorAndEnd(c, "Failed to create Dot compaction test payload")
	}
	rec := httptest.NewRecorder()
	probe, _ := gin.CreateTestContext(rec)
	probe.Request = c.Request.Clone(s.withBPSTestEvidence(c.Request.Context(), c))
	probe.Request.URL.Path = "/v1/responses/compact"
	probe.Request.Header.Set("Session-Id", "dot-compact-test-"+uuid.NewString())
	result, err := s.openaiGatewayService.Forward(probe.Request.Context(), probe, account, body)
	if err != nil {
		return s.sendErrorAndEnd(c, err.Error())
	}
	if result == nil || result.ClientDisconnect || rec.Code != http.StatusOK ||
		gjson.GetBytes(rec.Body.Bytes(), "output.0.type").String() != "compaction" ||
		!strings.HasPrefix(gjson.GetBytes(rec.Body.Bytes(), "output.0.encrypted_content").String(), "dot-summary-v1:") {
		return s.sendErrorAndEnd(c, "Dot compaction returned no portable summary")
	}
	s.sendEvent(c, TestEvent{Type: "content", Text: "Dot model-generated compaction succeeded"})
	s.sendEvent(c, TestEvent{Type: "test_complete", Success: true})
	return nil
}
