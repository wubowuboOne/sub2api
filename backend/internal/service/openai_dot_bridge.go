package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const openAIDotBridgePath = "/internal/v1/responses"

type openAIDotBridgeRequestKey struct{}

type openAIDotBridgeSessionKey struct{}

var openAIDotBridgeTransport = func() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// The sidecar is a private Compose service. Its own request carries the
	// selected account proxy for Dot's Cloud egress; never proxy this hop.
	transport.Proxy = nil
	transport.ForceAttemptHTTP2 = true
	return transport
}()

var openAIDotBridgeClient = &http.Client{
	Transport: openAIDotBridgeTransport,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func (s *OpenAIGatewayService) buildOpenAIDotBridgeRequest(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	token string,
) (*http.Request, error) {
	if s == nil || s.cfg == nil {
		return nil, errors.New("Dot Cloud bridge is not configured")
	}
	baseURL := strings.TrimSpace(s.cfg.Gateway.OpenAIDotBridgeURL)
	bridgeToken := strings.TrimSpace(s.cfg.Gateway.OpenAIDotBridgeToken)
	if baseURL == "" || len(bridgeToken) < 32 {
		return nil, errors.New("Dot Cloud bridge requires a private URL and a shared token of at least 32 characters")
	}
	parsedBase, err := url.Parse(baseURL)
	if err != nil || parsedBase.Host == "" || parsedBase.User != nil || parsedBase.RawQuery != "" || parsedBase.Fragment != "" ||
		(parsedBase.Scheme != "http" && parsedBase.Scheme != "https") {
		return nil, errors.New("Dot Cloud bridge URL must be an HTTP(S) base URL without credentials, query, or fragment")
	}
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("OpenAI OAuth access token is unavailable for Dot Cloud bridge")
	}
	target := strings.TrimRight(baseURL, "/") + openAIDotBridgePath
	req, err := http.NewRequestWithContext(context.WithValue(ctx, openAIDotBridgeRequestKey{}, struct{}{}), http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build Dot Cloud bridge request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	req.Header.Set("X-Dot-Bridge-Token", bridgeToken)
	req.Header.Set("X-Sub2API-Upstream-Token", token)
	req.Header.Set("X-Sub2API-OpenAI-Account-ID", account.GetChatGPTAccountID())
	req.Header.Set("X-Sub2API-OpenAI-FedRAMP", strconv.FormatBool(account.IsChatGPTAccountFedRAMP()))
	scope := fmt.Sprintf("%d:%d", account.ID, getAPIKeyIDFromContext(c))
	session, _ := ctx.Value(openAIDotBridgeSessionKey{}).(string)
	if session = firstNonEmptyString(session, codexClientSessionID(c)); session != "" {
		scope += ":" + hashSensitiveValueForLog(session)
	}
	req.Header.Set("X-Sub2API-Session-Scope", scope)
	return req, nil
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
	resp, resultErr = openAIDotBridgeClient.Do(req)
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
	return fmt.Errorf("Dot Cloud bridge returned HTTP %d", resp.StatusCode)
}
