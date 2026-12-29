package service

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Install before the tool stream: that converter treats every data line as
// a separate event. Never infer a compact request from a beta header or from
// old checkpoints in a normal conversation.
func (s *OpenAIGatewayService) adaptNativeCompactResponse(c *gin.Context, account *Account, resp *http.Response, stream bool) {
	if !stream || !isOpenAINativeCompactionV2(c) || account == nil || account.Platform != PlatformOpenAI ||
		resp == nil || resp.Body == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return
	}
	limit := maxOpenAIConcatenatedJSONBytes
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
		limit = min(limit, s.cfg.Gateway.MaxLineSize)
	}
	resp.Body = &nativeCompactStream{ReadCloser: resp.Body, source: bufio.NewReader(resp.Body), limit: limit, accountID: account.ID}
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
}

func preserveNativeCompactTerminal(c *gin.Context, account *Account, kind string, data []byte) bool {
	return (kind == "response.completed" || kind == "response.done") && account != nil && account.Platform == PlatformOpenAI &&
		isOpenAINativeCompactionV2(c) && responsesOutputHasCompactionItem([]byte(gjson.GetBytes(data, "response").Raw))
}

// Read one SSE record at a time; JSON-only relays may ignore stream:true.
// No pipe/goroutine: Close still interrupts upstream reads. The budget limits
// adaptation, not forwarding. On overflow replay the prefix and stream as-is.
type nativeCompactStream struct {
	io.ReadCloser
	source                  *bufio.Reader
	pending                 []byte
	limit                   int
	bypass                  bool
	err                     error
	accountID               int64
	responseID              string
	nextSeq, nextIndex      int64
	added                   gjson.Result
	addedIndex              int64
	done, ambiguous, failed bool
	completedItem           string
}

func (r *nativeCompactStream) Read(p []byte) (int, error) {
	for len(r.pending) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		if r.bypass {
			return r.source.Read(p)
		}
		r.pending = r.readRecord()
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func (r *nativeCompactStream) readRecord() []byte {
	var wire []byte
	rawJSON := false
	for {
		line, err := r.source.ReadSlice('\n')
		wire = append(wire, line...)
		if len(wire) > r.limit {
			r.bypass = true
			if err != bufio.ErrBufferFull {
				r.err = err
			}
			return wire
		}
		if len(wire) == len(line) {
			rawJSON = bytes.HasPrefix(bytes.TrimSpace(line), []byte("{"))
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			r.err = err
			if err != io.EOF || len(wire) == 0 {
				return wire
			}
			break
		}
		if !rawJSON && (bytes.Equal(line, []byte("\n")) || bytes.Equal(line, []byte("\r\n"))) {
			break
		}
	}
	return r.adaptRecord(wire, rawJSON)
}

func (r *nativeCompactStream) adaptRecord(wire []byte, rawJSON bool) []byte {
	var fields, data bytes.Buffer
	var name string
	if rawJSON {
		data.Write(wire)
	} else {
		for line := range strings.SplitSeq(string(wire), "\n") {
			line = strings.TrimSuffix(line, "\r")
			if event, ok := extractOpenAISSEEventLine(line); ok {
				name = event
			} else if part, ok := extractOpenAISSEDataLine(line); ok {
				data.WriteString(part)
				data.WriteByte('\n')
			} else if line != "" {
				fields.WriteString(line)
				fields.WriteByte('\n')
			}
		}
	}
	var single bytes.Buffer
	// Only an explicit stream sentinel can stand in for the missing terminal.
	// EOF, an added item or a failed attempt is not evidence of success.
	if r.completedItem != "" && !r.failed && !r.ambiguous && r.responseID != "" && bytes.Equal(bytes.TrimSpace(data.Bytes()), []byte("[DONE]")) {
		id, _ := json.Marshal(r.responseID)
		return []byte(fmt.Sprintf("event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":%d,\"response\":{\"id\":%s,\"object\":\"response\",\"status\":\"completed\",\"output\":[%s]}}\n\n", r.nextSeq, id, r.completedItem))
	}
	if data.Len() == 0 || json.Compact(&single, data.Bytes()) != nil {
		return wire
	}
	payload := single.String()
	root := gjson.Parse(payload)
	if !root.IsObject() {
		return wire
	}
	kind := effectiveOpenAISSEEventType(single.Bytes(), name)
	seq := root.Get("sequence_number")
	next := r.nextSeq
	if seq.Type == gjson.Number && seq.Int() > next {
		next = seq.Int()
	}
	r.nextSeq = next + 1

	switch kind {
	case "error", "response.failed", "response.incomplete", "response.canceled", "response.cancelled":
		r.failed = true
		return wire
	case "response.created", "response.in_progress":
		if id := root.Get("response.id").Str; id != "" {
			r.responseID = strings.Clone(id)
		}
	case "response.output_item.added", "response.output_item.done":
		idx := root.Get("output_index").Int()
		if idx >= r.nextIndex {
			r.nextIndex = idx + 1
		}
		item := root.Get("item")
		if isResponsesCompactionItemType(item.Get("type").Str) {
			if kind == "response.output_item.done" {
				if r.done {
					r.ambiguous = true
				}
				r.done = true
				if nativeCheckpoint(item) {
					r.completedItem = strings.Clone(item.Raw)
				}
			} else {
				// Relays may reserve an index in added, but supply the encrypted field only at completion.
				if r.added.Exists() && !sameNativeCheckpoint(r.added, item) {
					r.ambiguous = true
				}
				if !r.added.Exists() || nativeCheckpoint(item) {
					r.added, r.addedIndex = gjson.Parse(strings.Clone(item.Raw)), idx
				}
			}
		}
	case "response.completed", "response.done", "response.compaction", "", "message":
		r.completedItem = ""
		return r.complete(wire, fields.String(), root, kind, next)
	default:
		return wire
	}
	// A few relays send the type only in the SSE event field. The next
	// consumer may be a data-only parser. Also fold pretty-printed JSON.
	if root.Get("type").Str == "" || bytes.Count(data.Bytes(), []byte("\n")) > 1 || rawJSON {
		payload = openAICompatPayloadWithEventType(payload, kind)
		return []byte(fields.String() + "event: " + kind + "\ndata: " + payload + "\n\n")
	}
	return wire
}

func nativeCheckpoint(item gjson.Result) bool {
	switch item.Get("status").Str {
	case "failed", "incomplete", "cancelled", "canceled":
		return false
	}
	return isResponsesCompactionItemType(item.Get("type").Str) && strings.TrimSpace(item.Get("encrypted_content").Str) != ""
}

func sameNativeCheckpoint(a, b gjson.Result) bool {
	aID, bID := a.Get("id").Str, b.Get("id").Str
	return (aID == "" || bID == "" || aID == bID) && (!nativeCheckpoint(a) || !nativeCheckpoint(b) || a.Get("encrypted_content").Str == b.Get("encrypted_content").Str)
}

// The client consumes checkpoint items from done, not from completed.output.
// Do not replay a request, guess between conflicting checkpoints, or manufacture
// opaque state from text. Keep the upstream terminal even if repair is impossible.
func (r *nativeCompactStream) complete(wire []byte, fields string, root gjson.Result, kind string, seq int64) []byte {
	envelope := root
	if wrapped := root.Get("data"); wrapped.IsObject() && !root.Get("response").Exists() && !root.Get("output").Exists() {
		envelope = wrapped
	}
	resp := envelope.Get("response")
	nested := resp.IsObject()
	if !nested {
		resp = envelope
	}
	if status := resp.Get("status").Str; status != "" && status != "completed" {
		return wire
	}
	if outerStatus := root.Get("status").Str; outerStatus == "failed" || outerStatus == "incomplete" || outerStatus == "cancelled" || outerStatus == "canceled" {
		return wire
	}
	if openAIStreamPayloadFailureType([]byte(envelope.Raw)) != "" {
		return wire
	}
	output := resp.Get("output")
	if nested && !output.Exists() && envelope.Get("output").IsArray() {
		output = envelope.Get("output")
		patched, err := sjson.SetRaw(resp.Raw, "output", output.Raw)
		if err != nil {
			return wire
		}
		resp = gjson.Parse(patched)
	}
	if kind == "" || kind == "message" || kind == "response.compaction" {
		if !output.IsArray() || (resp.Get("status").Str != "completed" && !responsesOutputHasCompactionItem([]byte(resp.Raw))) {
			return wire
		}
	}
	var checkpoint gjson.Result
	var index int64
	count := 0
	output.ForEach(func(i, item gjson.Result) bool {
		if isResponsesCompactionItemType(item.Get("type").Str) {
			count++
			checkpoint, index = item, i.Int()
		}
		return true
	})
	id := resp.Get("id").Str
	if (id != "" && r.responseID != "" && id != r.responseID) || count > 1 ||
		(checkpoint.Exists() && r.added.Exists() && !sameNativeCheckpoint(checkpoint, r.added)) {
		r.ambiguous = true
	}
	if !r.failed && !checkpoint.Exists() && nativeCheckpoint(r.added) && !r.ambiguous && !r.done {
		checkpoint = r.added
		if !output.Exists() || output.IsArray() {
			updated, err := sjson.SetRaw(resp.Raw, "output.-1", checkpoint.Raw)
			if err == nil {
				resp = gjson.Parse(updated)
			}
		}
	}
	if r.added.Exists() {
		index = r.addedIndex
	} else if index < r.nextIndex {
		index = r.nextIndex
	}
	insert := !r.done && !r.ambiguous && nativeCheckpoint(checkpoint) && (!r.failed || count == 1)
	if !r.done {
		logger.LegacyPrintf("service.openai_gateway", "[OpenAI] native_compaction account_id=%d terminal_items=%d added_checkpoint=%t repaired_done=%t ambiguous=%t", r.accountID, count, nativeCheckpoint(r.added), insert, r.ambiguous)
	}
	payload := resp.Raw
	if !nested && strings.HasPrefix(envelope.Get("type").Str, "response.") {
		payload, _ = sjson.Delete(payload, "type")
		payload, _ = sjson.Delete(payload, "sequence_number")
	}
	if id == "" {
		id := envelope.Get("response_id").Str
		if id == "" {
			id = r.responseID
		}
		if id != "" {
			payload, _ = sjson.Set(payload, "id", id)
		}
	}
	payload = nativeCompactUsage(payload, resp.Get("usage"), envelope.Get("usage"))
	// Do not reserialize a complete, standard SSE record.
	if !insert && nested && root.Get("type").Str == "response.completed" &&
		payload == root.Get("response").Raw && !bytes.HasPrefix(bytes.TrimSpace(wire), []byte("{")) &&
		bytes.Count(wire, []byte("data:")) == 1 {
		return wire
	}
	terminal := `{"type":"response.completed"}`
	if nested {
		terminal, _ = sjson.Set(envelope.Raw, "type", "response.completed")
	}
	terminal, _ = sjson.SetRaw(terminal, "response", payload)
	var frame bytes.Buffer
	if insert {
		fmt.Fprintf(&frame, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"sequence_number\":%d,\"output_index\":%d,\"item\":%s}\n\n", seq, index, checkpoint.Raw)
		seq++
	}
	terminal, _ = sjson.Set(terminal, "sequence_number", seq)
	frame.WriteString(fields)
	frame.WriteString("event: response.completed\ndata: ")
	frame.WriteString(terminal)
	frame.WriteString("\n\n")
	return frame.Bytes()
}

func nativeCompactUsage(payload string, usage, outer gjson.Result) string {
	if !usage.Exists() && outer.IsObject() {
		usage = outer
		payload, _ = sjson.SetRaw(payload, "usage", usage.Raw)
	}
	if usage.IsObject() {
		for _, pair := range [][2]string{{"prompt_tokens", "input_tokens"}, {"completion_tokens", "output_tokens"}, {"prompt_tokens_details", "input_tokens_details"}, {"completion_tokens_details", "output_tokens_details"}} {
			if src := usage.Get(pair[0]); src.Exists() && !usage.Get(pair[1]).Exists() {
				payload, _ = sjson.SetRaw(payload, "usage."+pair[1], src.Raw)
			}
		}
		usage = gjson.Get(payload, "usage")
	}

	in, out := usage.Get("input_tokens"), usage.Get("output_tokens")
	if in.Type == gjson.Number && out.Type == gjson.Number && !usage.Get("total_tokens").Exists() {
		payload, _ = sjson.Set(payload, "usage.total_tokens", in.Int()+out.Int())
	}
	return payload
}
