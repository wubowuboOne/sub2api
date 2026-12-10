package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestLocalCompactWire(t *testing.T) {
	const summary = "旧事实 α\ncall id: 333\n"
	for _, state := range []string{"", "opaque.part2.with.more.dots", " a.\nb "} {
		token, ok := encodeLocalCompact(summary, state)
		require.True(t, ok)
		got, blob, err := readLocalCompact(token)
		require.NoError(t, err)
		require.Equal(t, summary, got)
		require.Equal(t, state, blob)
	}
	for _, value := range []string{"gAAAA-native", "a plain but unmarked string", localCompactPrefix + "YQ", localCompactPrefix + ".opaque", localCompactPrefix + "YQ==.opaque", localCompactPrefix + "YR.opaque", localCompactPrefix + "_w.opaque", localCompactPrefix + "YQ." + strings.Repeat("x", maxLocalCompactState+1)} {
		_, _, err := readLocalCompact(value)
		require.ErrorIs(t, err, errLocalCompact)
	}
	text := strings.Repeat("A", maxLocalCompactSummary)
	_, ok := encodeLocalCompact(text, "")
	require.True(t, ok)
	_, ok = encodeLocalCompact(text+"!", "")
	require.False(t, ok)
	_, ok = encodeLocalCompact(" ", "")
	require.False(t, ok)
	_, ok = encodeLocalCompact("x", strings.Repeat("s", maxLocalCompactState+1))
	require.False(t, ok)
	require.Nil(t, buildDeepSeekCompactResponse(&apicompat.ResponsesResponse{}, "  "))
	require.Nil(t, buildDeepSeekCompactResponse(&apicompat.ResponsesResponse{}, text+"!"))
}

func TestLocalCompactProjectionPreservesGrokStateAndTail(t *testing.T) {
	const state = " opaque.with.periods "
	output, err := convertGrokResponseToOpenAICompact([]byte(`{"output":[{"type":"reasoning","encrypted_content":" opaque.with.periods "},{"type":"message","content":[{"type":"output_text","text":"早先的事实: Α33"}]}]}`))
	require.NoError(t, err)
	token := gjson.GetBytes(output, "output.0.encrypted_content").String()
	// A real client can discard summary, id AND status on replay.
	compact, err := json.Marshal(map[string]string{"type": "compaction", "encrypted_content": token})
	require.NoError(t, err)
	const tail = `, {"type":"function_call","call_id":"call_72","name":"example","arguments":"{}"}, {"type":"function_call_output","call_id":"call_72","output":"result","n":9007199254740993}, {"role":"user","content":"continue"}`
	input := []byte(`{"model":"grok","input":[` + string(compact) + tail + `]}`)
	patched, err := convertOpenAICompactInputsForGrok(input)
	require.NoError(t, err)
	require.Equal(t, state, gjson.GetBytes(patched, "input.0.encrypted_content").String())
	require.Contains(t, gjson.GetBytes(patched, "input.1.content.0.text").String(), "早先的事实: Α33")
	require.Equal(t, "call_72", gjson.GetBytes(patched, "input.2.call_id").String())
	require.Equal(t, "result", gjson.GetBytes(patched, "input.3.output").String())
	require.Equal(t, "9007199254740993", gjson.GetBytes(patched, "input.3.n").Raw)
	require.Equal(t, "continue", gjson.GetBytes(patched, "input.4.content").String())
	require.NotContains(t, string(patched), localCompactPrefix)
	other, changed, err := expandLocalCompactions(input, false)
	require.NoError(t, err)
	require.True(t, changed)
	require.Contains(t, string(other), tail)
	require.NotContains(t, string(other), state)
	require.Equal(t, "assistant", gjson.GetBytes(other, "input.0.role").String())
	require.Contains(t, gjson.GetBytes(other, "input.0.content.0.text").String(), "早先的事实: Α33")
	require.Contains(t, string(input), token) // source not mutated
	// Unmarked native, old untagged text, tool arguments, and escaped JSON
	// literals are NOT candidates for decoding or stripping.
	foreign := []byte(`{"input":[{"type":"compaction","encrypted_content":"gAAAA-native"},{"type":"function_call_output","output":"sub2api-compact-v1:not a checkpoint"}]}`)
	untouched, changed, err := expandLocalCompactions(foreign, false)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, foreign, untouched)
	opaqueOnly, err := convertGrokResponseToOpenAICompact([]byte(`{"output":[{"type":"reasoning","encrypted_content":"native-no-readable-summary"}]}`))
	require.NoError(t, err)
	require.Equal(t, "native-no-readable-summary", gjson.GetBytes(opaqueOnly, "output.0.encrypted_content").String())
}

func TestLocalCompactNestedAndInvalid(t *testing.T) {
	token, ok := encodeLocalCompact("nested summary", "")
	require.True(t, ok)
	makeBody := func(role, token string) []byte {
		b, err := json.Marshal(map[string]any{"input": []any{map[string]any{"role": role, "content": []any{map[string]string{"type": "input_text", "text": "before"}, map[string]string{"type": "compaction_summary", "encrypted_content": token}, map[string]string{"type": "input_text", "text": "after"}}}}})
		require.NoError(t, err)
		return b
	}
	for _, role := range []string{"user", "assistant"} {
		b, c, err := expandLocalCompactions(makeBody(role, token), false)
		require.NoError(t, err)
		require.True(t, c)
		require.Equal(t, "nested summary", gjson.GetBytes(b, "input.0.content.1.text").String())
		require.Equal(t, "after", gjson.GetBytes(b, "input.0.content.2.text").String())
	}
	extras := []byte(`{"input":[{"type":"compaction","encrypted_content":"` + token + `","summary":[{"text":"nested summary"}],"content":[{"type":"output_text","text":"distinct fact"},{"type":"encrypted_content","text":"not visible text"}]}]}`)
	b, _, err := expandLocalCompactions(extras, false)
	require.NoError(t, err)
	require.Contains(t, string(b), "distinct fact")
	require.NotContains(t, string(b), "not visible text")
	require.Equal(t, 1, strings.Count(string(b), "nested summary"))
	for _, role := range []string{"developer", "system", ""} {
		b, _, err := expandLocalCompactions(makeBody(role, token), false)
		require.ErrorIs(t, err, errLocalCompact)
		require.Nil(t, b)
	}
	_, _, err = expandLocalCompactions(makeBody("user", localCompactPrefix+"bad!."), false)
	require.ErrorIs(t, err, errLocalCompact)
}

func TestLocalCompactHTTPChecksOriginalAdmissionAndWire(t *testing.T) {
	ds := buildDeepSeekCompactResponse(&apicompat.ResponsesResponse{}, "prior-fact-423")
	token := ds.Output[0].EncryptedContent
	require.Equal(t, localCompactPrefix+base64.RawURLEncoding.EncodeToString([]byte("prior-fact-423"))+".", token)
	// Response stub never supplies the test marker; inspect the outgoing body.
	for _, allowed := range []bool{true, false} {
		up := &httpUpstreamSequenceRecorder{responses: []*http.Response{openAICompatSSECompletedResponse("resp_native", "gpt-6.1-sol")}}
		s := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: up}
		a := dotTestAccount(false)
		a.Credentials["model_mapping"] = map[string]any{"gpt-6.1-sol": "gpt-6.1-sol"}
		raw := []byte(`{"model":"gpt-6.1-sol","stream":true,"input":[{"type":"compaction","encrypted_content":"` + token + `"},{"role":"user","content":"current-question-523"}]}`)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(raw))
		c.Set("api_key", &APIKey{ID: 19, AllowLongContext: allowed})
		_, err := s.Forward(c.Request.Context(), c, a, raw)
		if !allowed {
			var denied *APIKeyLongContextError
			require.ErrorAs(t, err, &denied)
			require.Empty(t, up.bodies)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, 200, w.Code)
		require.Len(t, up.bodies, 1)
		require.Contains(t, string(up.bodies[0]), "prior-fact-423")
		require.Contains(t, string(up.bodies[0]), "current-question-523")
		require.NotContains(t, string(up.bodies[0]), localCompactPrefix)
	}
}

func TestLocalCompactErrorIsNotAccountCongestion(t *testing.T) {
	resetOpenAIAdvancedSchedulerSettingCacheForTest()
	t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
	stats := newOpenAIAccountRuntimeStats()
	stats.now = func() time.Time { return time.Unix(10000, 0) }
	svc := &OpenAIGatewayService{cfg: &config.Config{}, rateLimitService: newOpenAIAdvancedSchedulerRateLimitService("true"), openaiAccountStats: stats}
	a := dotTestAccount(true)
	for _, tc := range []struct {
		status  int
		code    string
		invalid bool
	}{{400, "invalid_compaction", true}, {400, "another_error", false}, {429, "rate_limit_exceeded", false}, {502, "upstream_error", false}} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
		r := &http.Response{StatusCode: tc.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","code":"` + tc.code + `","message":"synthetic rejection"}}`))}
		err := svc.writeOpenAIDotBridgeHTTPError(c, r, writeResponsesError)
		_ = r.Body.Close()
		require.Equal(t, tc.status, w.Code)
		require.Equal(t, tc.invalid, errors.Is(err, errInvalidGatewayRequest))
		if tc.invalid {
			before, _, _ := stats.snapshot(a.ID)
			svc.ReportOpenAIAccountScheduleResult(a, "gpt-6.1-sol", false, nil, err)
			after, _, _ := stats.snapshot(a.ID)
			require.Equal(t, before, after)
		}
	}
}
