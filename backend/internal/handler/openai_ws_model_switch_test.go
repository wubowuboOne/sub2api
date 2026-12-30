//go:build unit

package handler

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const switchReply = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ANSWER_ONE"}]}`
const switchCall = `{"type":"function_call","name":"read","arguments":"{}","call_id":"call_switch","status":"completed"}`

// Capture the actual upstream requests on both transports, not the preflight body.
type codexSwitchUpstream struct {
	mu       sync.Mutex
	frames   []string
	first    string
	outputs  []string
	doneOnly bool
}

func (u *codexSwitchUpstream) handle(raw []byte) [][]byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.frames = append(u.frames, string(raw))
	n := len(u.frames)
	output := u.first
	if n > 1 {
		output = strings.Replace(switchReply, "ANSWER_ONE", fmt.Sprintf("ANSWER_%d", n), 1)
	}
	if n <= len(u.outputs) {
		output = u.outputs[n-1]
	}
	var events [][]byte
	if u.doneOnly && n == 1 {
		events = append(events, []byte(`{"type":"response.output_item.done","output_index":0,"item":`+output+`}`))
		output = ""
	}
	return append(events, []byte(fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_switch_%d","model":%q,"status":"completed","error":null,"output":[%s],"usage":{"input_tokens":5,"output_tokens":3}}}`, n, gjson.GetBytes(raw, "model").Str, output)))
}

func (u *codexSwitchUpstream) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if !strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range u.handle(raw) {
			fmt.Fprintf(w, "data: %s\n\n", event)
		}
		return
	}
	ws, err := coderws.Accept(w, req, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	for {
		_, raw, err := ws.Read(req.Context())
		if err != nil {
			return
		}
		for _, event := range u.handle(raw) {
			if ws.Write(req.Context(), coderws.MessageText, event) != nil {
				return
			}
		}
	}
}

func TestCodexWSSwitchHistory(t *testing.T) {
	for _, kind := range []string{service.AccountTypeOAuth, service.AccountTypeAPIKey} {
		for _, mode := range []string{service.OpenAIWSIngressModeCtxPool, service.OpenAIWSIngressModeHTTPBridge, service.OpenAIWSIngressModePassthrough} {
			for _, scenario := range []string{"store_true", "store_omit", "legacy", "trim_status", "repeat_user", "older_checkpoint", "partial_checkpoint", "new_instruction", "delta_compact", "compacted_done", "double_compact", "repeat_after_checkpoint", "legacy_compacted_done"} {
				if scenario == "legacy_compacted_done" && mode != service.OpenAIWSIngressModePassthrough {
					continue
				}
				t.Run(strings.Join([]string{kind, mode, scenario}, "/"), func(t *testing.T) {
					runCodexWSHistory(t, kind, mode, scenario)
				})
			}
		}
	}
}

func runCodexWSHistory(t *testing.T, kind, mode, scenario string) {
	const cp = `{"type":"compaction","encrypted_content":"checkpoint-A"}`
	const cp2 = `{"type":"compaction","encrypted_content":"checkpoint-B"}`
	const next = `{"type":"message","role":"user","content":"NEXT_USER"}`
	const instruction = `{"type":"message","role":"developer","content":"new instructions"}`
	const trigger = `{"type":"compaction_trigger"}`
	user := gjson.Get(codexContinuationFirst, "input.0").Raw
	u := &codexSwitchUpstream{first: switchReply}
	body := codexContinuationFirst
	set := func(key, raw string) {
		t.Helper()
		var err error
		body, err = sjson.SetRaw(body, key, raw)
		require.NoError(t, err)
	}
	input := func(items ...string) { set("input", "["+strings.Join(items, ",")+"]") }
	want := []string{user, switchReply, next}
	delta := []string{next}
	switch scenario {
	case "store_true":
		set("store", "true")
	case "store_omit":
		var err error
		body, err = sjson.Delete(body, "store")
		require.NoError(t, err)
	case "trim_status":
		u.first = strings.Replace(switchReply, `"role"`, `"id":"msg_one","status":"completed","role"`, 1)
		delta = want
		want = []string{user, u.first, next}
	case "repeat_user":
		delta, want = []string{user}, []string{user, switchReply, user}
	case "older_checkpoint", "partial_checkpoint", "new_instruction", "repeat_after_checkpoint":
		input(cp, user)
		delta, want = []string{cp, next}, []string{cp, user, switchReply, next}
		if scenario == "new_instruction" {
			delta, want = []string{instruction, cp, next}, append([]string{instruction}, want...)
		}
		if scenario == "repeat_after_checkpoint" {
			delta, want = []string{cp, user}, []string{cp, user, switchReply, user}
		}
	case "compacted_done", "legacy_compacted_done":
		input(user, trigger)
		u.first, u.doneOnly, want = cp, true, []string{cp, next}
	case "delta_compact":
		u.outputs, want = []string{switchReply, cp}, []string{cp, next}
	case "double_compact":
		input(user, trigger)
		u.outputs, want = []string{cp, cp2}, []string{cp2, next}
	}
	server := httptest.NewServer(u)
	defer server.Close()
	h, headers := codexContinuationHarness(t, server.URL, kind, mode, strings.HasPrefix(scenario, "legacy"))
	defer issue600Finish(t, h, headers)
	send := func() {
		t.Helper()
		issue715WSSend(t, h.clientConn, body)
		response := issue715WSRead(t, h.clientConn)
		require.Equal(t, "response.completed", gjson.GetBytes(response, "type").Str, string(response))
		set("previous_response_id", gjson.GetBytes(response, "response.id").Raw)
	}
	send()
	turns := 2
	if scenario == "delta_compact" || scenario == "double_compact" {
		input(trigger)
		send()
		turns++
	}
	if scenario == "partial_checkpoint" {
		input(next)
		send()
		turns++
		delta = []string{cp, user, switchReply, user}
		want = append(want, strings.Replace(switchReply, "ANSWER_ONE", "ANSWER_2", 1), user)
	}
	set("model", `"gpt-6.1-sol"`)
	input(delta...)
	send()
	u.mu.Lock()
	defer u.mu.Unlock()
	require.Len(t, u.frames, turns)
	if scenario == "double_compact" || scenario == "delta_compact" {
		require.Equal(t, 1, strings.Count(u.frames[1], "compaction_trigger"))
		if scenario == "double_compact" {
			require.Equal(t, 1, strings.Count(u.frames[0], "compaction_trigger"))
			require.NotContains(t, u.frames[1], "ORIGINAL_3607467")
		}
	}
	wire := gjson.Parse(u.frames[turns-1])
	require.Equal(t, "gpt-6.1-sol", wire.Get("model").Str)
	require.False(t, wire.Get("previous_response_id").Exists())
	require.JSONEq(t, "["+strings.Join(want, ",")+"]", wire.Get("input").Raw)
}

func TestCodexWSModelSwitch(t *testing.T) {
	for _, kind := range []string{service.AccountTypeOAuth, service.AccountTypeAPIKey} {
		for _, mode := range []string{service.OpenAIWSIngressModeCtxPool, service.OpenAIWSIngressModeHTTPBridge, service.OpenAIWSIngressModePassthrough} {
			for _, change := range []string{"delta", "full", "checkpoint", "checkpoint_pointer", "full_pointer", "switch_back", "tool"} {
				for _, style := range []string{"message", "agent"} {
					if change == "tool" && style == "agent" {
						continue
					}
					t.Run(strings.Join([]string{kind, mode, change, style}, "/"), func(t *testing.T) {
						runCodexSwitch(t, kind, mode, change, style)
					})
				}
			}
		}
	}
}

func runCodexSwitch(t *testing.T, kind, mode, change, style string) {
	u := &codexSwitchUpstream{first: switchReply}
	if style == "agent" {
		u.first = issue715Agent
	}
	if change == "tool" {
		u.first = switchCall
	}
	server := httptest.NewServer(u)
	defer server.Close()
	h, headers := codexContinuationHarness(t, server.URL, kind, mode, false)
	defer issue600Finish(t, h, headers)
	send := func(body string) string {
		t.Helper()
		issue715WSSend(t, h.clientConn, body)
		reply := issue715WSRead(t, h.clientConn)
		require.Equal(t, "response.completed", gjson.GetBytes(reply, "type").Str, string(reply))
		return gjson.GetBytes(reply, "response.id").Str
	}
	body := codexContinuationFirst
	if change == "tool" {
		var err error
		body, err = sjson.SetRaw(body, "tools", `[{"type":"function","name":"read","parameters":{"type":"object"}}]`)
		require.NoError(t, err)
	}
	first := send(body)
	set := func(key, value string) {
		t.Helper()
		var err error
		body, err = sjson.Set(body, key, value)
		require.NoError(t, err)
	}
	set("model", "gpt-6.1-sol")
	set("instructions", "Continue task")
	if change != "full" && change != "checkpoint" {
		set("previous_response_id", first)
	}
	items := `{"type":"message","role":"user","content":"SECOND_TURN"}`
	switch change {
	case "full", "full_pointer":
		items = gjson.Get(codexContinuationFirst, "input.0").Raw + `,` + u.first + `,` + items
	case "checkpoint", "checkpoint_pointer":
		set("client_metadata.x-codex-window-id", "window-B")
		items = `{"type":"compaction","encrypted_content":"fixture-checkpoint"},` + items
	case "tool":
		items = `{"type":"function_call_output","call_id":"call_switch","output":"SECOND_TURN"}`
	}
	body, err := sjson.SetRaw(body, "input", "["+items+"]")
	require.NoError(t, err)
	second := send(body)
	if change == "switch_back" {
		set("model", "gpt-6.3-astra")
		set("previous_response_id", second)
		set("input.0.content", "THIRD_TURN")
		send(body)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	count := 2
	if change == "switch_back" {
		count++
	}
	require.Len(t, u.frames, count)
	for i, raw := range u.frames[1:] {
		wire := gjson.Parse(raw)
		require.False(t, wire.Get("previous_response_id").Exists(), raw)
		require.Equal(t, "Continue task", wire.Get("instructions").Str)
		require.Equal(t, 1, strings.Count(raw, "SECOND_TURN"))
		if i == 0 {
			require.Equal(t, "gpt-6.1-sol", wire.Get("model").Str)
		} else {
			require.Equal(t, "gpt-6.3-astra", wire.Get("model").Str)
			require.Equal(t, 1, strings.Count(raw, "THIRD_TURN"))
			require.Equal(t, 1, strings.Count(raw, "ANSWER_2"))
		}
		if strings.HasPrefix(change, "checkpoint") {
			require.Len(t, wire.Get("input").Array(), 2)
			require.Equal(t, "fixture-checkpoint", wire.Get("input.0.encrypted_content").Str)
			require.NotContains(t, raw, "ORIGINAL_3607467")
			continue
		}
		require.Len(t, wire.Get("input").Array(), 3+2*i)
		require.Equal(t, 1, strings.Count(raw, "ORIGINAL_3607467"))
		require.JSONEq(t, u.first, wire.Get("input.1").Raw)
		if change == "tool" {
			require.Equal(t, "call_switch", wire.Get("input.2.call_id").Str)
		}
	}
}
