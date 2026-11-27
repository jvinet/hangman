package vet

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jvinet/hangman/internal/config"
)

// chatServer answers chat completions with each pass's answer, picked by
// the schema the system prompt carries, and records the requests.
type chatServer struct {
	reply    func(w http.ResponseWriter, pass string)
	requests []map[string]any
	auth     []string
	mu       sync.Mutex // the handler runs on the server's goroutines
}

func (s *chatServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req map[string]any
	_ = json.Unmarshal(body, &req)
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.auth = append(s.auth, r.Header.Get("Authorization"))
	s.mu.Unlock()
	pass := PassRead
	// Only the compare pass's instructions name description_says: its
	// data holds the account, warnings and all.
	if strings.Contains(string(body), "description_says") {
		pass = PassCompare
	}
	if s.reply != nil {
		s.reply(w, pass)
		return
	}
	answer := goodAccount
	if pass == PassCompare {
		answer = goodComparison
	}
	writeChat(w, answer, "stop")
}

func writeChat(w http.ResponseWriter, content, finish string) {
	resp := map[string]any{
		"model": "deepseek-v4-pro",
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": finish,
			"message": map[string]any{"role": "assistant", "content": content},
		}},
		"usage": map[string]any{"prompt_tokens": 1200, "completion_tokens": 300},
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func newChat(t *testing.T, s *chatServer, format string) *OpenAI {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return &OpenAI{
		Client: srv.Client(), URL: srv.URL + "/v1/chat/completions", ModelName: "deepseek-v4-pro",
		Key: "sk-test", ResponseFormat: format,
	}
}

func TestOpenAIRequests(t *testing.T) {
	for _, format := range []string{config.FormatJSONSchema, config.FormatJSONObject, config.FormatNone} {
		t.Run(format, func(t *testing.T) {
			s := &chatServer{}
			res := vetter(newChat(t, s, format)).Vet(context.Background(), bashRequest("ls\n", "list"), bashEnv)
			s.mu.Lock()
			defer s.mu.Unlock()
			if res.State != Done || res.Comparison == nil || res.Answered() != "deepseek-v4-pro" ||
				res.Answers[0].InputTokens != 1200 {
				t.Fatalf("result: %+v", res)
			}
			if len(s.requests) != 2 || s.auth[0] != "Bearer sk-test" {
				t.Fatalf("%d requests, auth %q", len(s.requests), s.auth)
			}
			req := s.requests[0]
			msgs, _ := req["messages"].([]any)
			if req["model"] != "deepseek-v4-pro" || len(msgs) != 2 || req["max_tokens"] != nil || req["tools"] != nil {
				t.Fatalf("request: %v", req)
			}
			rf, _ := req["response_format"].(map[string]any)
			switch format {
			case config.FormatJSONSchema:
				js, _ := rf["json_schema"].(map[string]any)
				if rf["type"] != "json_schema" || js["strict"] != true || js["name"] != "hangman_read" {
					t.Errorf("response_format: %v", rf)
				}
			case config.FormatJSONObject:
				if rf["type"] != "json_object" {
					t.Errorf("response_format: %v", rf)
				}
			default:
				if rf != nil {
					t.Errorf("response_format: %v", rf)
				}
			}
		})
	}
}

func TestOpenAIFailures(t *testing.T) {
	cases := map[string]struct {
		reply func(w http.ResponseWriter)
		want  string
	}{
		"http error": {func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error": {"message": "invalid api key"}}`)
		}, "HTTP 401: invalid api key"},
		"cut off": {func(w http.ResponseWriter) { writeChat(w, `{"summ`, "length") }, "cut off at the token limit"},
		"filtered": {
			func(w http.ResponseWriter) { writeChat(w, "", "content_filter") },
			"content filter stopped the answer",
		},
		"empty":     {func(w http.ResponseWriter) { writeChat(w, " ", "stop") }, "the answer is empty"},
		"not json":  {func(w http.ResponseWriter) { _, _ = io.WriteString(w, "<html>bad gateway</html>") }, "isn't JSON"},
		"no choice": {func(w http.ResponseWriter) { _, _ = io.WriteString(w, `{"choices": []}`) }, "no choices"},
		"refusal": {func(w http.ResponseWriter) {
			_, _ = io.WriteString(w, `{"choices": [{"message": {"content": null, "refusal": "I can't help"}}]}`)
		}, "the model refused: I can't help"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := &chatServer{reply: func(w http.ResponseWriter, _ string) { tc.reply(w) }}
			res := vetter(newChat(t, s, config.FormatJSONObject)).Vet(context.Background(), bashRequest("ls\n", "d"), bashEnv)
			if res.State != Failed || !strings.Contains(res.Error, tc.want) {
				t.Fatalf("result: %+v", res)
			}
		})
	}
}

func TestOpenAIMaxTokens(t *testing.T) {
	s := &chatServer{}
	o := newChat(t, s, config.FormatJSONObject)
	o.MaxTokens = 4096
	vetter(o).Vet(context.Background(), bashRequest("ls\n", "d"), bashEnv)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.requests[0]["max_tokens"] != float64(4096) {
		t.Fatalf("max_tokens: %v", s.requests[0]["max_tokens"])
	}
}

func TestLoadKey(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if key, err := LoadKey(write("ok", "sk-abc\n", 0o600)); err != nil || key != "sk-abc" {
		t.Fatalf("key %q: %v", key, err)
	}
	for name, tc := range map[string]struct {
		body string
		mode os.FileMode
		want string
	}{
		"readable": {"sk-abc", 0o644, "can be read by other accounts (mode 0644)"},
		"group":    {"sk-abc", 0o640, "can be read by other accounts (mode 0640)"},
		"empty":    {"\n", 0o600, "is empty"},
		"two keys": {"sk-a\nsk-b\n", 0o600, "alone, on one line"},
	} {
		if _, err := LoadKey(write(name, tc.body, tc.mode)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
