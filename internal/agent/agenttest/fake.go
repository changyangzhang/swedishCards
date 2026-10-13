// Package agenttest provides a fake OpenAI Responses API server for tests.
package agenttest

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/openai/openai-go/v3/option"
)

// Request is a decoded /responses request body.
type Request map[string]any

// SchemaName returns text.format.name ("" when no schema), which identifies
// the agent that sent the request.
func (r Request) SchemaName() string {
	text, _ := r["text"].(map[string]any)
	format, _ := text["format"].(map[string]any)
	name, _ := format["name"].(string)
	return name
}

// Input returns the request's input item list.
func (r Request) Input() []any {
	in, _ := r["input"].([]any)
	return in
}

// UserText concatenates the text of every input_text part (or plain string
// content) in the request's user messages.
func (r Request) UserText() string {
	var s string
	for _, it := range r.Input() {
		m, _ := it.(map[string]any)
		switch c := m["content"].(type) {
		case string:
			s += c
		case []any:
			for _, p := range c {
				pm, _ := p.(map[string]any)
				if t, ok := pm["text"].(string); ok {
					s += t
				}
			}
		}
	}
	return s
}

// Server is a fake /responses endpoint. Handler maps each request to a reply
// built with Text or Call; it's called concurrently for parallel agents.
type Server struct {
	*httptest.Server
	mu       sync.Mutex
	requests []Request
}

// New starts a fake server; it is closed automatically at test end.
func New(t *testing.T, handler func(Request) any) *Server {
	t.Helper()
	s := &Server{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			t.Errorf("unexpected path %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req Request
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		s.mu.Lock()
		s.requests = append(s.requests, req)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(handler(req))
	}))
	t.Cleanup(s.Close)
	return s
}

// Options points a Runner at the fake server with retries disabled.
func (s *Server) Options() []option.RequestOption {
	return []option.RequestOption{option.WithBaseURL(s.URL), option.WithMaxRetries(0)}
}

// Requests returns a copy of every request received so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// Text is a completed response whose output is a single message with text.
func Text(id, text string) map[string]any {
	return response(id, "completed", []any{map[string]any{
		"type": "message", "id": "msg_" + id, "role": "assistant", "status": "completed",
		"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}},
	}})
}

// JSON is Text with v marshalled as the output text.
func JSON(id string, v any) map[string]any {
	b, _ := json.Marshal(v)
	return Text(id, string(b))
}

// Call is a completed response containing one function call.
func Call(id, callID, name, args string) map[string]any {
	return response(id, "completed", []any{map[string]any{
		"type": "function_call", "id": "fc_" + callID, "call_id": callID,
		"name": name, "arguments": args, "status": "completed",
	}})
}

// Incomplete is a response cut off by max_output_tokens.
func Incomplete(id string) map[string]any {
	r := response(id, "incomplete", []any{})
	r["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}
	return r
}

func response(id, status string, output []any) map[string]any {
	return map[string]any{
		"id": id, "object": "response", "status": status, "model": "test",
		"output": output,
		"usage":  map[string]any{"input_tokens": 10, "output_tokens": 5, "total_tokens": 15},
	}
}
