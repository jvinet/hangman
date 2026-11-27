package vet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/jvinet/hangman/internal/config"
)

// maxResponse bounds what hangman reads back from a backend.
const maxResponse = 4 << 20

// OpenAI calls an OpenAI-compatible chat completions endpoint. A chat
// completion with no tools in the request can't call one.
type OpenAI struct {
	Client         *http.Client
	URL            string
	ModelName      string
	Key            string
	ResponseFormat string // config.FormatJSONSchema, FormatJSONObject or FormatNone
	MaxTokens      int    // 0 leaves it to the endpoint
}

// Name implements Backend.
func (o *OpenAI) Name() string { return config.VetOpenAI }

// Model implements Backend.
func (o *OpenAI) Model() string { return o.ModelName }

// LoadKey reads an API key file. It refuses a file other accounts can read:
// approved commands run as another account on this machine.
func LoadKey(path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return "", fmt.Errorf("%s can be read by other accounts (mode %04o), and approved commands run as "+
			"another account here: run chmod 600 on it", path, perm)
	}
	b, err := os.ReadFile(path) //nolint:gosec // the configured key file
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(b))
	switch {
	case key == "":
		return "", fmt.Errorf("%s is empty", path)
	case strings.ContainsAny(key, " \t\r\n"):
		return "", fmt.Errorf("%s must hold the key alone, on one line", path)
	}
	return key, nil
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	ResponseFormat any           `json:"response_format,omitempty"`
	Model          string        `json:"model"`
	Messages       []chatMessage `json:"messages"`
	MaxTokens      int           `json:"max_tokens,omitempty"`
}

type apiError struct {
	Message string `json:"message"`
}

type chatResponse struct {
	Error   *apiError `json:"error"`
	Model   string    `json:"model"`
	Choices []struct {
		Message struct {
			Content *string `json:"content"`
			Refusal *string `json:"refusal"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

func (o *OpenAI) request(c *Call) chatRequest {
	r := chatRequest{
		Model: o.ModelName, MaxTokens: o.MaxTokens,
		Messages: []chatMessage{{Role: "system", Content: c.System}, {Role: "user", Content: c.User}},
	}
	switch o.ResponseFormat {
	case config.FormatJSONSchema:
		r.ResponseFormat = map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name": "hangman_" + c.Pass, "strict": true, "schema": c.Schema,
			},
		}
	case config.FormatJSONObject:
		r.ResponseFormat = map[string]string{"type": "json_object"}
	}
	return r
}

// Complete implements Backend.
func (o *OpenAI) Complete(ctx context.Context, c *Call) (*Answer, error) {
	body, err := json.Marshal(o.request(c))
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+o.Key)
	client := o.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }() //nolint:errcheck // read in full below
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	switch {
	case err != nil:
		return nil, err
	case len(data) > maxResponse:
		return nil, fmt.Errorf("the endpoint's response is larger than %s", size(maxResponse))
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("the endpoint answered HTTP %d: %s", resp.StatusCode, errorText(data))
	}
	return parseChat(data)
}

func parseChat(data []byte) (*Answer, error) {
	var r chatResponse
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("the endpoint's response isn't JSON: %w", err)
	}
	if r.Error != nil {
		return nil, fmt.Errorf("the endpoint returned an error: %s", firstLine(r.Error.Message))
	}
	if len(r.Choices) == 0 {
		return nil, errors.New("the endpoint returned no choices")
	}
	ch := r.Choices[0]
	switch {
	case ch.Message.Refusal != nil && *ch.Message.Refusal != "":
		return nil, fmt.Errorf("the model refused: %s", firstLine(*ch.Message.Refusal))
	case ch.FinishReason == "length":
		return nil, errors.New("the answer was cut off at the token limit (vetting.openai.max_tokens)")
	case ch.FinishReason == "content_filter":
		return nil, errors.New("the endpoint's content filter stopped the answer. " +
			"A payload that trips a safety filter is suspect in itself")
	case ch.Message.Content == nil || strings.TrimSpace(*ch.Message.Content) == "":
		return nil, fmt.Errorf("the answer is empty (finish_reason %q)", ch.FinishReason)
	}
	return &Answer{
		Text: *ch.Message.Content, Model: r.Model,
		InputTokens: r.Usage.PromptTokens, OutputTokens: r.Usage.CompletionTokens,
	}, nil
}

// errorText is the message in an error response, or the start of its body.
func errorText(data []byte) string {
	var r struct {
		Error *apiError `json:"error"`
	}
	if json.Unmarshal(data, &r) == nil && r.Error != nil && r.Error.Message != "" {
		return firstLine(r.Error.Message)
	}
	return firstLine(string(data))
}

// firstLine is the first line of s, at most 300 bytes, for an error
// message. The TUI escapes it: it can come from the endpoint or the model.
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = strings.ToValidUTF8(s[:300], "") + "…"
	}
	return s
}
