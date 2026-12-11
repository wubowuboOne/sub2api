package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const openAIDotBridgePath = "/internal/v1/responses"

type openAIDotBridgeRequestKey struct{}

type openAIDotBridgeSessionKey struct{}

type openAIDotProbeKey struct{}

// Only the account-test service grants this account-bound diagnostic scope.
// Inspect credentials without changing scheduler state or permitting normal traffic.
func allowOpenAIDotAccountProbe(ctx context.Context, account *Account) bool {
	if account == nil || !account.IsOpenAIDotBridgeEnabled() || ctx.Value(openAIDotProbeKey{}) != account.ID {
		return false
	}
	probe := *account
	probe.Schedulable = true
	probe.PerformancePaused = false
	probe.RateLimitResetAt = nil
	probe.OverloadUntil = nil
	probe.TempUnschedulableUntil = nil
	return probe.IsSchedulable()
}

type openAIDotBridgeSender interface {
	Do(*http.Request) (*http.Response, error)
}

func (s *OpenAIGatewayService) buildOpenAIDotBridgeRequest(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	token string,
) (*http.Request, error) {
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("OpenAI OAuth access token is unavailable for Dot Cloud bridge")
	}
	// The HTTP request is carried only over the worker's Unix socket.
	target := "http://dot.invalid" + openAIDotBridgePath
	if IsOpenAIResponsesCompactPath(c) {
		target += "/compact"
	}
	req, err := http.NewRequestWithContext(context.WithValue(ctx, openAIDotBridgeRequestKey{}, struct{}{}), http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build Dot Cloud bridge request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	req.Header.Set("X-Sub2API-Upstream-Token", token)
	req.Header.Set("X-Sub2API-OpenAI-Account-ID", account.GetChatGPTAccountID())
	req.Header.Set("X-Sub2API-OpenAI-FedRAMP", strconv.FormatBool(account.IsChatGPTAccountFedRAMP()))
	scope := fmt.Sprintf("%d:%d", account.ID, getAPIKeyIDFromContext(c))
	session, _ := ctx.Value(openAIDotBridgeSessionKey{}).(string)
	if session = firstNonEmptyString(session, openAIDotBridgeBodySessionID(body), codexClientSessionID(c)); session != "" {
		scope += ":" + hashSensitiveValueForLog(session)
	}
	req.Header.Set("X-Sub2API-Session-Scope", scope)
	return req, nil
}

// openAIDotBridgeBodySessionID keeps the worker's in-memory response/thread
// cache scoped to the stable conversation identity carried by Responses
// clients. Some clients omit the session-id header or rotate it between turns
// while keeping their body session/cache key stable.
func openAIDotBridgeBodySessionID(body []byte) string {
	return firstNonEmptyString(
		gjson.GetBytes(body, "client_metadata.session_id").String(),
		gjson.GetBytes(body, "prompt_cache_key").String(),
		gjson.GetBytes(body, "session_id").String(),
	)
}

func (s *OpenAIGatewayService) doOpenAIDotBridge(req *http.Request, account *Account, proxyURL string) (resp *http.Response, resultErr error) {
	if req == nil || account == nil {
		return nil, errors.New("Dot Cloud bridge request is incomplete")
	}
	if account.RequireInitialProxy() {
		if err := account.ValidateInitialProxy(); err != nil {
			return nil, err
		}
		proxyURL = openAIAccountProxyURL(account)
	}
	route, scoped := openAIRequestProxyFromContext(req.Context(), account.ID)
	if route != nil && !account.OpenAIRequestProxyEnabled() {
		return nil, denyOpenAITurn("account_binding_changed")
	}
	if account.OpenAIRequestProxyEnabled() {
		if !scoped || account.RequireInitialProxy() || account.AuthConnectionID != "" {
			return nil, errOpenAIRequestProxyUnavailable
		}
		var err error
		req, err = route.bind(req)
		if err != nil {
			return nil, err
		}
		proxyURL = route.proxy
	}
	if s.excelOAuthReauth != nil {
		if err := s.excelOAuthReauth.validateAuthConnectionPolicy(req.Context(), account); err != nil {
			return nil, err
		}
	}
	req, safetyInfo := s.applySafetyPromptToRequest(req, account)
	req.Header.Set("X-Sub2API-Proxy-URL", strings.TrimSpace(proxyURL))
	req, phaseGuard := s.guardOpenAIHTTPRequest(req, account)
	req, finishHeaderTimeout := guardOpenAIResponseHeaderTimeout(req, account)
	defer func() {
		if phaseGuard != nil {
			resp, resultErr = phaseGuard.finish(resp, resultErr)
		}
		resultErr = finishHeaderTimeout(resp, resultErr)
		if resp != nil {
			if resp.Request == nil {
				resp.Request = req
			}
			resp = s.wrapSafetyPromptResponse(resp, safetyInfo)
		}
		if route != nil {
			route.complete(req.Context(), resp, resultErr, nil)
		}
	}()
	if phaseGuard != nil && phaseGuard.ctx.Err() != nil {
		return nil, context.Cause(phaseGuard.ctx)
	}
	if err := s.priorityLatencyBeforeSend(req.Context(), account); err != nil {
		return nil, err
	}
	if err := s.fenceAuthConnectionEgress(req.Context(), req, account); err != nil {
		return nil, err
	}
	observeAttempt := s.observePriorityAttempt(req, account)
	sender := s.dotBridgeSender
	if sender == nil {
		sender = &s.dotBridgeWorker
	}
	resp, resultErr = sender.Do(req)
	observeAttempt(resp, resultErr)
	if resultErr == nil && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_ = resp.Body.Close()
		return nil, errors.New("Dot Cloud bridge returned a redirect")
	}
	return resp, resultErr
}

// A transport error after dispatch is ambiguous for a stateful turn. Commit
// an error so the handler cannot resubmit it to a different account.
func finishOpenAIDotBridgeError(c *gin.Context, writeError compatErrorWriter, err error) error {
	if !IsResponseCommitted(c) && !c.Writer.Written() && c.Request.Context().Err() == nil {
		writeError(c, http.StatusBadGateway, "upstream_error", "Dot Cloud bridge request failed")
	}
	MarkResponseCommitted(c)
	return fmt.Errorf("Dot Cloud bridge: %v", err)
}

func (s *OpenAIGatewayService) writeOpenAIDotBridgeHTTPError(c *gin.Context, resp *http.Response, writeError compatErrorWriter) error {
	body := s.readUpstreamErrorBody(resp)
	message := sanitizeUpstreamErrorMessage(extractUpstreamErrorMessage(body))
	if message == "" {
		message = "Dot Cloud bridge rejected the request"
	}
	errorType := gjson.GetBytes(body, "error.type").String()
	if errorType == "" {
		errorType = "upstream_error"
	}
	if hit, code, policyMessage := detectOpenAICyberPolicy(body); hit {
		MarkOpsCyberPolicy(c, CyberPolicyMark{Code: code, Message: policyMessage, UpstreamStatus: resp.StatusCode})
	}
	if retryAfter := resp.Header.Get("Retry-After"); retryAfter != "" {
		c.Header("Retry-After", retryAfter)
	}
	MarkResponseCommitted(c)
	writeError(c, resp.StatusCode, errorType, message)
	if resp.StatusCode == http.StatusBadRequest && errorType == "invalid_request_error" && gjson.GetBytes(body, "error.code").String() == "invalid_compaction" {
		return fmt.Errorf("%w: Dot compact history is unreadable", errInvalidGatewayRequest)
	}
	return fmt.Errorf("Dot Cloud bridge returned HTTP %d", resp.StatusCode)
}
