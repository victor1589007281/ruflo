package api

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestPromptTooLongFromBody(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"anthropic invalid_request prompt too long", 400, `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 1100000 tokens > 1000000 maximum"}}`, true},
		{"responses context_length_exceeded", 400, `{"error":{"code":"context_length_exceeded","message":"Your input is too long"}}`, true},
		{"raw text maximum context length", 400, `maximum context length exceeded`, true},
		{"plain 400 other", 400, `{"error":{"type":"invalid_request_error","message":"bad tool name"}}`, false},
		{"status 200 ignored", 200, `prompt is too long`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ptl := promptTooLongFromBody(c.status, []byte(c.body))
			if (ptl != nil) != c.want {
				t.Fatalf("promptTooLongFromBody=%v want %v", ptl, c.want)
			}
			if ptl != nil && !strings.Contains(strings.ToLower(ptl.Error()), "prompt is too long") {
				t.Fatalf("normalized message must contain prompt is too long: %q", ptl.Error())
			}
		})
	}
}

func TestPromptTooLongErrorHelpers(t *testing.T) {
	if got := NewPromptTooLongError("context_length_exceeded").Error(); !strings.Contains(got, "prompt is too long") {
		t.Fatalf("NewPromptTooLongError should prefix marker, got %q", got)
	}
	if got := NewPromptTooLongError("Prompt is too long: x").Error(); got != "Prompt is too long: x" {
		t.Fatalf("already-normalized message should be unchanged, got %q", got)
	}
	if !IsPromptTooLongError(&PromptTooLongError{Message: "prompt is too long"}) {
		t.Fatal("typed PTL not recognized")
	}
	rse := &ResponsesStreamError{Type: "invalid_request_error", Code: "context_length_exceeded", Message: "too many tokens"}
	if !IsPromptTooLongError(rse) {
		t.Fatal("ResponsesStreamError PTL not recognized")
	}
	if !IsPromptTooLongError(fmt.Errorf("wrapped: %w", rse)) {
		t.Fatal("wrapped PTL not recognized")
	}
	if IsPromptTooLongError(errors.New("connection reset")) {
		t.Fatal("non-PTL wrongly recognized")
	}
	if msg := PromptTooLongMessage(rse); !strings.Contains(msg, "prompt is too long") {
		t.Fatalf("PromptTooLongMessage=%q", msg)
	}
}
