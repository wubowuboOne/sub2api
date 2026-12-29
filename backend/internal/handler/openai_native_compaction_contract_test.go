//go:build unit

package handler

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type nativeCompactFixture struct {
	service.HTTPUpstream
	reply       string
	contentType string
	ids         []int64
	bodies      [][]byte
}

func (u *nativeCompactFixture) Do(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
	b, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	u.ids = append(u.ids, id)
	u.bodies = append(u.bodies, b)
	contentType := u.contentType
	if contentType == "" {
		contentType = "text/event-stream"
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{contentType}}, Body: io.NopCloser(strings.NewReader(u.reply))}, nil
}

func TestNativeCompactionContractHTTP(t *testing.T) {
	const cmp = `{"type":"compaction","id":"cmp_fixture","encrypted_content":"opaque-fixture"}`
	const alias = `{"type":"compaction_summary","id":"cmp_fixture","encrypted_content":"opaque-fixture","vendor":5}`
	const summary = `{"type":"compaction_summary","summary":"resume here"}`
	const msg = `{"type":"message","id":"msg_echo","role":"assistant","content":[{"type":"output_text","text":"OK"}]}`
	const user = `{"type":"message","role":"user","content":"track fixture-724"}`
	const rs = `{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"r-fixture"}`
	const raw = `const r = 7; text(r);`
	const wrapped = `{"input":"const r = 7; text(r);"}`
	const agent = `{"type":"function_call_output","namespace":"agent","name":"ide_context","output":"file fixture.go"}`
	const trigger = `{"type":"compaction_trigger"}`
	const tools = `[{"type":"custom","name":"exec","description":"Accepts raw JavaScript source text, not JSON, quoted strings, or markdown code fences.","format":{"type":"text"}}]`
	tool := func(payload string) string {
		b, _ := json.Marshal(payload)
		return `{"type":"custom_tool_call","name":"exec","id":"ctc_1","call_id":"call_1","input":` + string(b) + `}`
	}
	evt := func(index int, item string) string {
		return fmt.Sprintf("event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":%d,\"item\":%s}\n\n", index, item)
	}
	terminal := func(output string) string {
		return "event: response.completed\ndata: " + `{"type":"response.completed","response":{"id":"resp_probe","object":"response","status":"completed","output":[` + output + `],"usage":{"input_tokens":244632,"output_tokens":1484,"output_tokens_details":{"reasoning_tokens":1479},"total_tokens":246116}}}` + "\n\n"
	}

	const function = `{"type":"function_call","name":"exec","id":"fc_1","call_id":"call_1","arguments":"{\"input\":\"const r = 7; text(r);\"}"}`
	valid := evt(0, cmp) + terminal(cmp)
	jsonReply := gjson.Get(strings.TrimSpace(strings.SplitN(terminal(alias), "data: ", 2)[1]), "response").Raw
	added := strings.ReplaceAll(evt(3, alias), "output_item.done", "output_item.added")
	multiline := strings.ReplaceAll(strings.Replace(terminal(alias), `"output":[`, "\"output\":[\ndata: ", 1), "\n", "\r\n")
	ok := evt(0, msg) + terminal(msg)
	compact := user + "," + agent + "," + trigger
	for _, accountType := range []string{service.AccountTypeOAuth, service.AccountTypeAPIKey} {
		for _, pass := range []bool{false, true} {
			for _, tc := range []struct {
				name, in string
				reply    string
				want     string
			}{
				{"valid", compact, valid, "compact"},
				{"added_only", compact, added + terminal(""), "alias"},
				{"added_and_terminal", compact, added + terminal(alias), "alias"},
				{"added_placeholder", compact, strings.Replace(added, alias, `{"type":"compaction_summary","id":"cmp_fixture"}`, 1) + terminal(alias), "alias"},
				{"alias_done", compact, evt(0, alias) + terminal(alias), "alias"},
				{"alias_multiline", compact, multiline, "alias"},
				{"json", compact, jsonReply, "alias"},
				{"wrapped_json", compact, `{"data":` + jsonReply + `}`, "alias"},
				{"flattened_done", compact, "data: " + strings.Replace(jsonReply, "{", `{"type":"response.done",`, 1) + "\n\n", "alias"},
				{"ordinary_terminal", cmp + "," + user, terminal(cmp), "untouched"},
				{"compact_ok", compact, ok, "ordinary"},
				{"plaintext_summary", compact, terminal(summary), "summary"},
				{"conflicting_ids", compact, evt(0, cmp) + terminal(strings.Replace(cmp, "cmp_fixture", "cmp_other", 1)), "conflict"},
				{"multiple_checkpoints", compact, terminal(cmp + "," + cmp), "multiple"},
				{"done_only", compact, evt(0, cmp) + terminal(msg), "done_only"},
				{"terminal_only", compact, terminal(cmp), "terminal_only"},
				{"shorter_terminal", compact, evt(0, rs) + evt(1, msg) + terminal(cmp), "shorter"},
				{"ordinary_ok", cmp + "," + user, ok, "ordinary"},
				{"wrapped_exec", cmp + "," + user, evt(0, tool(wrapped)) + terminal(tool(wrapped)), "exec"},
				{"function_exec", cmp + "," + user, evt(0, function) + terminal(function), "exec"},
			} {
				t.Run(fmt.Sprintf("%s/passthrough=%t/%s", accountType, pass, tc.name), func(t *testing.T) {
					u := &nativeCompactFixture{reply: tc.reply}
					if strings.HasPrefix(tc.reply, "{") {
						u.contentType = "application/json"
					}
					h := newOpenAIResponsesFailoverTestHandler(t, u, service.Account{ID: 1, Platform: service.PlatformOpenAI, Type: accountType, Status: service.StatusActive, Schedulable: true, Credentials: map[string]any{"api_key": "synthetic", "access_token": "synthetic"}, Extra: map[string]any{"openai_passthrough": pass, "openai_responses_supported": true}})
					model := "gpt-6.3-astra"
					if tc.want == "exec" || tc.name == "valid" {
						model = "gpt-6.2-sol"
					}
					b := `{"model":"` + model + `","store":false,"stream":true,"instructions":"finish the task","reasoning":{"effort":"high"},"tools":` + tools + `,"input":[` + tc.in + `]}`
					w := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(w)
					c.Request = httptest.NewRequest("POST", "/v1/responses", strings.NewReader(b))
					c.Request.Header.Set("Content-Type", "application/json")
					c.Request.Header.Set("User-Agent", "codex_cli_rs/0.178.0-alpha.5")
					c.Request.Header.Set("Originator", "codex_cli_rs")
					gid := int64(3132)
					c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 99, AllowLongContext: true, GroupID: &gid, Group: &service.Group{ID: gid, Platform: service.PlatformOpenAI}, User: &service.User{ID: 100}})
					c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 100})
					h.Responses(c)

					require.Equal(t, []int64{1}, u.ids, w.Body.String())
					if tc.in == compact {
						require.True(t, service.HasCompactionTriggerInInput(u.bodies[0]))
					}
					require.Equal(t, http.StatusOK, w.Code, w.Body.String())
					var final, done gjson.Result
					checkpoints := 0
					for _, line := range strings.Split(w.Body.String(), "\n") {
						data, found := strings.CutPrefix(line, "data: ")
						if !found {
							continue
						}
						switch gjson.Get(data, "type").String() {
						case "response.output_item.done":
							done = gjson.Get(data, "item")
							if done.Get("type").String() == "compaction" || done.Get("type").String() == "compaction_summary" {
								require.False(t, final.Exists(), "checkpoint must precede completion")
								if strings.HasPrefix(tc.name, "added_") {
									require.Equal(t, int64(3), gjson.Get(data, "output_index").Int())
								}
								if tc.name == "shorter_terminal" {
									require.Equal(t, int64(2), gjson.Get(data, "output_index").Int())
								}
								checkpoints++
								require.Equal(t, "opaque-fixture", done.Get("encrypted_content").String())
							}
						case "response.completed":
							final = gjson.Get(data, "response")
						}
					}
					require.Equal(t, int64(1484), final.Get("usage.output_tokens").Int(), w.Body.String())
					switch tc.want {
					case "compact":
						require.Equal(t, 1, checkpoints)
						require.Equal(t, "opaque-fixture", final.Get(`output.#(type=="compaction").encrypted_content`).String())
					case "done_only":
						require.Equal(t, 1, checkpoints)
						require.JSONEq(t, "["+msg+"]", final.Get("output").Raw)
					case "terminal_only", "shorter":
						t.Logf("checkpoint_done=%d terminal_has_checkpoint=%t", checkpoints, final.Get(`output.#(type=="compaction").encrypted_content`).Exists())
						require.Equal(t, 1, checkpoints)
						require.JSONEq(t, "["+cmp+"]", final.Get("output").Raw)
					case "alias":
						require.Equal(t, 1, checkpoints, w.Body.String())
						require.Equal(t, "resp_probe", final.Get("id").String())
						require.JSONEq(t, alias, done.Raw)
						require.JSONEq(t, alias, final.Get("output.0").Raw)
					case "untouched":
						require.Zero(t, checkpoints)
						require.JSONEq(t, cmp, final.Get("output.0").Raw)
					case "ordinary":
						require.Equal(t, "OK", final.Get("output.0.content.0.text").String())
						require.Zero(t, checkpoints)
					case "summary":
						require.Zero(t, checkpoints)
						require.JSONEq(t, summary, final.Get("output.0").Raw)
					case "conflict":
						require.Equal(t, 1, checkpoints)
						require.Equal(t, "cmp_fixture", done.Get("id").String())
						require.Equal(t, "cmp_other", final.Get("output.0.id").String())
					case "multiple":
						require.Zero(t, checkpoints)
						require.JSONEq(t, "["+cmp+","+cmp+"]", final.Get("output").Raw)
					case "exec":
						for _, call := range []gjson.Result{done, final.Get("output.0")} {
							require.Equal(t, "custom_tool_call", call.Get("type").String())
							require.Equal(t, raw, call.Get("input").String())
							require.Equal(t, "call_1", call.Get("call_id").String())
						}
					}
				})
			}
		}
	}
}
