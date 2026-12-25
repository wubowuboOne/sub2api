//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestNormalizeOpenAIAPIKeyCodexLegacyContext(t *testing.T) {
	original := []byte(`{"model":"gpt-6.3-astra","input":[{"type":"function_call_output","namespace":"agent","name":"goal_objective","output":"Keep the current objective."},{"type":"function_call_output","namespace":"functions","name":"run","call_id":"call_real","output":"tool result"}]}`)
	ctx := apicompat.WithCodexLegacyContextSource(context.Background(), original)

	got := normalizeOpenAIAPIKeyCodexLegacyContext(ctx, &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, original)
	require.NotEqual(t, original, got)
	require.Equal(t, "message", gjson.GetBytes(got, "input.0.type").String())
	require.Contains(t, gjson.GetBytes(got, "input.0.content.0.text").String(), "Keep the current objective.")
	require.Equal(t, "function_call_output", gjson.GetBytes(got, "input.1.type").String())
	require.Equal(t, "call_real", gjson.GetBytes(got, "input.1.call_id").String())

	// A legitimate tool result is not classified as Codex ambient context.
	withRealCallID := []byte(`{"input":[{"type":"function_call_output","namespace":"agent","name":"goal_objective","call_id":"call_real","output":"tool result"}]}`)
	realCtx := apicompat.WithCodexLegacyContextSource(context.Background(), withRealCallID)
	require.Equal(t, withRealCallID, normalizeOpenAIAPIKeyCodexLegacyContext(realCtx, &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, withRealCallID))

	// Other upstream account types and missing ingress provenance are unchanged.
	require.Equal(t, original, normalizeOpenAIAPIKeyCodexLegacyContext(ctx, &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}, original))
	require.Equal(t, original, normalizeOpenAIAPIKeyCodexLegacyContext(context.Background(), &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, original))
}
