//go:build unit

package service

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func nativeRelayBody(source io.ReadCloser, marked bool, status int) io.ReadCloser {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	if marked {
		MarkOpenAINativeCompactionV2(c)
	}
	resp := &http.Response{StatusCode: status, Body: source, Header: http.Header{}}
	(&OpenAIGatewayService{}).adaptNativeCompactResponse(c, &Account{Platform: PlatformOpenAI}, resp, true)
	return resp.Body
}

func TestNativeCompactionRelayFrames(t *testing.T) {
	const cmp = `{"type":"compaction_summary","encrypted_content":"opaque:abc","id":"cmp_1","vendor":{"a":1}}`
	const created = "event: response.created\ndata: " + `{"type":"response.created","sequence_number":6,"response":{"id":"resp_one"}}` + "\n\n"
	const added = "event: response.output_item.added\ndata: " + `{"type":"response.output_item.added","output_index":1,"sequence_number":7,"item":` + cmp + "}\n\n"
	const done = "event: response.output_item.done\ndata: " + `{"type":"response.output_item.done","output_index":1,"sequence_number":8,"item":` + cmp + "}\n\n"
	const completed = "event: response.completed\ndata: " + `{"type":"response.completed","sequence_number":9,"response":{"status":"completed","id":"resp_one","output":[` + cmp + "]}}\n\n"
	const sentinel = "data: [DONE]\n\n"
	const failed = "event: response.failed\ndata: " + `{"type":"response.failed","response":{"status":"failed","output":[` + cmp + "]}}\n\n"
	const incomplete = "event: response.incomplete\ndata: " + `{"type":"response.incomplete","response":{"status":"incomplete","output":[` + cmp + "]}}\n\n"
	const usage = `"usage":{"prompt_tokens":431434,"completion_tokens":228,"prompt_tokens_details":{"cached_tokens":12000}}`
	for _, tc := range []struct {
		name, wire                      string
		wantIndex, doneSeq, terminalSeq int64
	}{
		{"event_only", created + added + "id: 42\r\nevent: response.completed\r\ndata: {\"response\":{\r\ndata: \"output\":[" + cmp + "]," + usage + "}}\r\n\r\n", 1, 8, 9},
		{"pretty_json", "{\n\"id\":\"resp_one\",\n\"object\":\"response.compaction\",\n\"output\":[{\"type\":\"message\"}," + cmp + "]," + usage + "}", 1, 0, 1},
		{"outer_usage", created + "data: " + `{"type":"response.done","response":{"status":"completed"},"output":[` + cmp + "]," + usage + "}\n\n", 0, 7, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := nativeRelayBody(io.NopCloser(iotest.OneByteReader(strings.NewReader(tc.wire))), true, 200)
			defer body.Close()
			data, err := io.ReadAll(body)
			require.NoError(t, err)
			var events []gjson.Result
			for _, frame := range strings.Split(strings.TrimSpace(string(data)), "\n\n") {
				var parsed openAICompatSSEFrameParser
				for _, line := range strings.Split(frame, "\n") {
					parsed.AddLine(line)
				}
				event, ok := parsed.Finish()
				require.True(t, ok, string(data))
				require.True(t, gjson.Valid(event.Data), event.Data)
				item := gjson.Parse(event.Data)
				require.Equal(t, event.EventType, item.Get("type").Str)
				events = append(events, item)
			}
			require.GreaterOrEqual(t, len(events), 2)
			d, c := events[len(events)-2], events[len(events)-1]
			require.Equal(t, "response.output_item.done", d.Get("type").Str)
			require.JSONEq(t, cmp, d.Get("item").Raw)
			require.Equal(t, tc.wantIndex, d.Get("output_index").Int())
			require.Equal(t, tc.doneSeq, d.Get("sequence_number").Int())
			require.Equal(t, tc.terminalSeq, c.Get("sequence_number").Int())
			require.Equal(t, "response.completed", c.Get("type").Str)
			require.Equal(t, "resp_one", c.Get("response.id").Str)
			require.Equal(t, int64(431434), c.Get("response.usage.input_tokens").Int())
			require.Equal(t, int64(12000), c.Get("response.usage.input_tokens_details.cached_tokens").Int())
			require.Equal(t, int64(431662), c.Get("response.usage.total_tokens").Int())
			if tc.name == "event_only" {
				require.Contains(t, string(data), "\n\nid: 42\nevent: response.completed\n")
			}
		})
	}
	for _, tc := range []struct {
		name, wire string
		marked     bool
		status     int
	}{
		{"valid", created + added + done + completed + sentinel, true, 200},
		{"non_compact", created + completed, false, 200},
		{"upstream_non_2xx", completed, true, 502},
		{"failed", created + added + failed + sentinel, true, 200},
		{"unfinished", created + added + incomplete + sentinel, true, 200},
		{"disconnect", created + done, true, 200},
		{"bare_done", created + added + sentinel, true, 200},
		{"opaque_non_json", "data: invalid\n\n", true, 200},
		{"conflicting", created + added + strings.Replace(completed, "cmp_1", "cmp_2", 1), true, 200},
		{"different_response", created + strings.Replace(completed, "resp_one", "resp_two", 1), true, 200},
		{"error_after_done", created + done + failed + sentinel, true, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := nativeRelayBody(io.NopCloser(strings.NewReader(tc.wire)), tc.marked, tc.status)
			defer body.Close()
			data, err := io.ReadAll(body)
			require.NoError(t, err)
			require.Equal(t, tc.wire, string(data))
		})
	}
	t.Run("explicit_sentinel_after_real_done", func(t *testing.T) {
		body := nativeRelayBody(io.NopCloser(strings.NewReader(created+done+sentinel)), true, 200)
		defer body.Close()
		data, err := io.ReadAll(body)
		require.NoError(t, err)
		require.Equal(t, 1, strings.Count(string(data), "event: response.output_item.done"))
		require.Equal(t, 1, strings.Count(string(data), "event: response.completed"))
		require.Contains(t, string(data), `"id":"resp_one"`)
	})
}

func TestNativeCompactionRelayStreamingAndClose(t *testing.T) {
	source, writer := io.Pipe()
	defer writer.Close()
	body := nativeRelayBody(source, true, 200)
	defer body.Close()
	received := make(chan string, 1)
	finished := make(chan error, 1)
	go func() {
		reader := bufio.NewReader(body)
		line, _ := reader.ReadString('\n')
		received <- line
		_, err := io.ReadAll(reader)
		finished <- err
	}()
	_, err := io.WriteString(writer, ": keepalive\n\n")
	require.NoError(t, err)
	select {
	case line := <-received:
		require.Equal(t, ": keepalive\n", line)
	case <-time.After(2 * time.Second):
		t.Fatal("heartbeat stalled waiting for terminal")
	}
	require.NoError(t, body.Close())
	select {
	case err := <-finished:
		require.ErrorIs(t, err, io.ErrClosedPipe)
	case <-time.After(2 * time.Second):
		t.Fatal("upstream read not interrupted")
	}
}
