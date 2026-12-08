package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/oplify/oplify-agent/internal/config"
)

func TestRouterFallbackOn429(t *testing.T) {
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
	}))
	defer srv1.Close()

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": "hello from fallback"}},
			},
		})
	}))
	defer srv2.Close()

	router := NewRouter([]config.ProviderConfig{
		{Name: "primary", BaseURL: srv1.URL, APIKey: "k1", Model: "m1", CooldownSec: 60},
		{Name: "backup", BaseURL: srv2.URL, APIKey: "k2", Model: "m2", CooldownSec: 60},
	}, 5*time.Second)

	res, err := router.ChatFirstHealthy(context.Background(), TierFast, []Message{{Role: "user", Content: "hi"}}, nil)
	if err != nil {
		t.Fatalf("expected fallback to succeed, got %v", err)
	}
	if res.ProviderName != "backup" || res.Content != "hello from fallback" {
		t.Fatalf("unexpected result: %+v", res)
	}

	statuses := router.Status()
	if statuses[0].Healthy {
		t.Fatalf("expected primary to be in cooldown")
	}
	if !statuses[1].Healthy {
		t.Fatalf("expected backup to remain healthy")
	}
}

func TestRouterAllCooldown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	router := NewRouter([]config.ProviderConfig{
		{Name: "only", BaseURL: srv.URL, APIKey: "k1", Model: "m1", CooldownSec: 30},
	}, 5*time.Second)

	_, err := router.ChatFirstHealthy(context.Background(), TierFast, []Message{{Role: "user", Content: "hi"}}, nil)
	if err == nil {
		t.Fatal("expected error from 429")
	}

	_, err = router.ChatFirstHealthy(context.Background(), TierFast, []Message{{Role: "user", Content: "hi"}}, nil)
	if !errors.Is(err, ErrAllProvidersInCooldown) {
		t.Fatalf("expected ErrAllProvidersInCooldown, got %v", err)
	}
}

func TestRouterPreservesToolCallExtraContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"choices":[{
				"message":{
					"role":"assistant",
					"tool_calls":[{
						"id":"call_1",
						"type":"function",
						"function":{"name":"web_search","arguments":"{\"query\":\"go\"}"},
						"extra_content":{"google":{"thought_signature":"sig123"}}
					}]
				}
			}]
		}`))
	}))
	defer srv.Close()

	router := NewRouter([]config.ProviderConfig{
		{Name: "gemini", BaseURL: srv.URL, APIKey: "k", Model: "gemini-flash-lite-latest", CooldownSec: 30},
	}, 5*time.Second)

	res, err := router.ChatFirstHealthy(context.Background(), TierFast, []Message{{Role: "user", Content: "hi"}}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(res.ToolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(res.ToolCalls))
	}
	b, err := json.Marshal(res.ToolCalls[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"thought_signature":"sig123"`) {
		t.Fatalf("expected thought_signature preserved in marshaled tool call, got %s", string(b))
	}
}

func TestRouterRetriesTransient503(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":503,"message":"high demand"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": "recovered on retry"}},
			},
		})
	}))
	defer srv.Close()

	router := NewRouter([]config.ProviderConfig{
		{Name: "gemini", BaseURL: srv.URL, APIKey: "k", Model: "m", CooldownSec: 30},
	}, 5*time.Second)

	res, err := router.ChatFirstHealthy(context.Background(), TierFast, []Message{{Role: "user", Content: "hi"}}, nil)
	if err != nil {
		t.Fatalf("expected transient 503 retry to succeed, got %v", err)
	}
	if res.Content != "recovered on retry" || attempts != 2 {
		t.Fatalf("unexpected result=%+v attempts=%d", res, attempts)
	}
	if !router.Status()[0].Healthy {
		t.Fatalf("expected provider to remain healthy after recovery")
	}
}

func TestClassifyPrompt(t *testing.T) {
	cases := []struct {
		in       string
		wantTier Tier
		wantText string
	}{
		{"Where do I live?", TierFast, "Where do I live?"},
		{"Remind me in 10 minutes to stretch", TierFast, "Remind me in 10 minutes to stretch"},
		{"/deep Where do I live?", TierReasoning, "Where do I live?"},
		{"/fast compare Go and Rust", TierFast, "compare Go and Rust"},
		{"Compare SQLite WAL vs Postgres for 1GB RAM", TierReasoning, "Compare SQLite WAL vs Postgres for 1GB RAM"},
		{"```go\nfunc main() {}\n```", TierReasoning, "```go\nfunc main() {}\n```"},
		{strings.Repeat("x", 405), TierReasoning, strings.Repeat("x", 405)},
	}
	for _, tc := range cases {
		gotTier, gotText := ClassifyPrompt(tc.in)
		if gotTier != tc.wantTier || gotText != tc.wantText {
			t.Errorf("ClassifyPrompt(%q) = (%s, %q), want (%s, %q)", tc.in, gotTier, gotText, tc.wantTier, tc.wantText)
		}
	}
}

func TestRouterDynamicTierOrdering(t *testing.T) {
	makeSrv := func(reply string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]any{"role": "assistant", "content": reply}},
				},
			})
		}))
	}
	gemSrv := makeSrv("from-gemini")
	defer gemSrv.Close()
	groqSrv := makeSrv("from-groq")
	defer groqSrv.Close()

	router := NewRouter([]config.ProviderConfig{
		{Name: "gemini", BaseURL: gemSrv.URL, APIKey: "k1", Model: "m-gem", CooldownSec: 30},
		{Name: "groq", BaseURL: groqSrv.URL, APIKey: "k2", Model: "m-groq", CooldownSec: 30},
	}, 5*time.Second)

	fastRes, err := router.ChatFirstHealthy(context.Background(), TierFast, []Message{{Role: "user", Content: "hi"}}, nil)
	if err != nil || fastRes.ProviderName != "gemini" {
		t.Fatalf("expected gemini for TierFast, got %+v (err=%v)", fastRes, err)
	}
	deepRes, err := router.ChatFirstHealthy(context.Background(), TierReasoning, []Message{{Role: "user", Content: "compare"}}, nil)
	if err != nil || deepRes.ProviderName != "groq" {
		t.Fatalf("expected groq for TierReasoning, got %+v (err=%v)", deepRes, err)
	}
}
