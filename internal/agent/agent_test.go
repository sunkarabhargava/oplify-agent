package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oplify/oplify-agent/internal/config"
	"github.com/oplify/oplify-agent/internal/llm"
	"github.com/oplify/oplify-agent/internal/store"
	"github.com/oplify/oplify-agent/internal/tools"
)

func TestRunnerToolLoopAndDedup(t *testing.T) {
	var callCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []map[string]any{
								{
									"id":   "call_1",
									"type": "function",
									"function": map[string]any{
										"name":      "memory_save",
										"arguments": `{"kind":"profile","content":"Prefers concise answers"}`,
									},
								},
							},
						},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": "Saved your preference!"}},
			},
		})
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := &config.Config{
		MaxSteps:           4,
		MaxConcurrency:     2,
		CallTimeout:        5 * time.Second,
		RunTimeout:         15 * time.Second,
		MaxHistoryMessages: 10,
		Providers: []config.ProviderConfig{
			{Name: "mock", BaseURL: srv.URL, APIKey: "k", Model: "m", CooldownSec: 30},
		},
	}

	rt := llm.NewRouter(cfg.Providers, cfg.CallTimeout)
	reg := tools.NewRegistry(st, "", "")
	runner := NewRunner(st, rt, reg, cfg)

	reply, err := runner.Run(context.Background(), 42, "telegram", "tg:42:1", "Remember I like concise answers")
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if reply != "Saved your preference!" {
		t.Fatalf("unexpected reply: %q", reply)
	}

	// Duplicate event key must be skipped.
	_, err = runner.Run(context.Background(), 42, "telegram", "tg:42:1", "Remember I like concise answers")
	if !errors.Is(err, ErrDuplicateEvent) {
		t.Fatalf("expected ErrDuplicateEvent, got %v", err)
	}

	profiles, err := st.GetProfileMemories(context.Background(), 42, 10)
	if err != nil || len(profiles) != 1 {
		t.Fatalf("expected saved profile memory, got %d (err=%v)", len(profiles), err)
	}
}

func TestRunnerMidTurnFallbackOnStep2Failure(t *testing.T) {
	var primaryCalls atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := primaryCalls.Add(1)
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []map[string]any{
								{
									"id":   "call_1",
									"type": "function",
									"function": map[string]any{
										"name":      "memory_save",
										"arguments": `{"kind":"profile","content":"Lives in Hyderabad"}`,
									},
								},
							},
						},
					},
				},
			})
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":503,"message":"high demand"}}`))
	}))
	defer primary.Close()

	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": "Noted via fallback!"}},
			},
		})
	}))
	defer fallback.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "fallback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := &config.Config{
		MaxSteps:           4,
		MaxConcurrency:     2,
		CallTimeout:        5 * time.Second,
		RunTimeout:         20 * time.Second,
		MaxHistoryMessages: 10,
		Providers: []config.ProviderConfig{
			{Name: "primary", BaseURL: primary.URL, APIKey: "k1", Model: "m1", CooldownSec: 30},
			{Name: "fallback", BaseURL: fallback.URL, APIKey: "k2", Model: "m2", CooldownSec: 30},
		},
	}

	rt := llm.NewRouter(cfg.Providers, cfg.CallTimeout)
	reg := tools.NewRegistry(st, "", "")
	runner := NewRunner(st, rt, reg, cfg)

	reply, err := runner.Run(context.Background(), 77, "telegram", "tg:77:1", "Remember I live in Hyderabad")
	if err != nil {
		t.Fatalf("expected mid-turn fallback to succeed, got %v", err)
	}
	if reply != "Noted via fallback!" {
		t.Fatalf("unexpected reply: %q", reply)
	}
}
