package telegram

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSplitMessage(t *testing.T) {
	msg := strings.Repeat("a", 50) + "\n" + strings.Repeat("b", 50)
	chunks := SplitMessage(msg, 60)
	if len(chunks) != 2 {
		t.Fatalf("expected 2 chunks, got %d", len(chunks))
	}
	if chunks[0] != strings.Repeat("a", 50) {
		t.Fatalf("unexpected first chunk: %q", chunks[0])
	}
	if chunks[1] != strings.Repeat("b", 50) {
		t.Fatalf("unexpected second chunk: %q", chunks[1])
	}
}

func TestSendTextHTMLAndFallbackOn400(t *testing.T) {
	var calls atomic.Int32
	var lastPayload map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		lastPayload = p
		if n == 1 {
			if p["parse_mode"] != "HTML" {
				t.Fatalf("expected HTML parse_mode on first attempt, got %v", p["parse_mode"])
			}
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	bot := &Bot{
		baseURL:    srv.URL,
		sendClient: srv.Client(),
	}
	if err := bot.SendText(context.Background(), 42, "**Hello** world"); err != nil {
		t.Fatalf("expected plain-text fallback to succeed, got %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 attempts (HTML then plain fallback), got %d", calls.Load())
	}
	if _, hasParseMode := lastPayload["parse_mode"]; hasParseMode {
		t.Fatalf("expected fallback attempt without parse_mode, got %v", lastPayload)
	}
}
