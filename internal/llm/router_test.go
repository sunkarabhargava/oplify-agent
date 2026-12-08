package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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

	res, err := router.ChatFirstHealthy(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil)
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

	_, err := router.ChatFirstHealthy(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil)
	if err == nil {
		t.Fatal("expected error from 429")
	}

	_, err = router.ChatFirstHealthy(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil)
	if !errors.Is(err, ErrAllProvidersInCooldown) {
		t.Fatalf("expected ErrAllProvidersInCooldown, got %v", err)
	}
}
