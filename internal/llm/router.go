package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oplify/oplify-agent/internal/config"
)

// Message represents an OpenAI-compatible chat message.
type Message struct {
	Role         string          `json:"role"`
	Content      string          `json:"content,omitempty"`
	ToolCalls    []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallID   string          `json:"tool_call_id,omitempty"`
	Name         string          `json:"name,omitempty"`
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
}

// ToolDef describes a callable function tool in OpenAI schema format.
type ToolDef struct {
	Type     string      `json:"type"`
	Function FunctionDef `json:"function"`
}

// FunctionDef defines a tool's name, description, and JSON schema parameters.
type FunctionDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// ToolCall represents a model-requested function invocation.
type ToolCall struct {
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	Function     FunctionCall    `json:"function"`
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
}

// FunctionCall holds the function name and raw JSON argument string.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ChatResult holds the model output and metadata about which provider handled it.
type ChatResult struct {
	Content      string
	ToolCalls    []ToolCall
	ProviderName string
	Model        string
}

// ProviderStatus reports runtime health for a configured LLM provider.
type ProviderStatus struct {
	Name          string
	Model         string
	Healthy       bool
	CooldownUntil time.Time
	LastError     string
}

// Tier selects which model capability ordering to prefer for a prompt.
type Tier string

const (
	TierFast      Tier = "fast"
	TierReasoning Tier = "reasoning"
)

var (
	fastOrder = map[string]int{
		"gemini":          0,
		"nvidia":          1,
		"gemini-fallback": 2,
		"cloudflare":      3,
		"groq":            4,
		"openrouter":      5,
	}
	reasoningOrder = map[string]int{
		"groq":            0,
		"gemini":          1,
		"gemini-fallback": 2,
		"cloudflare":      3,
		"nvidia":          4,
		"openrouter":      5,
	}
	reasoningKeywords = []string{
		"debug", "architect", "architecture", "design", "compare", "comparison",
		"tradeoff", "trade-off", "analyze", "analysis", "explain why", "refactor",
		"optimize", "review", "plan", "roadmap", "research", "deep dive",
		"pros and cons", "implement", "write code", "algorithm", "summarize",
	}
)

// ClassifyPrompt chooses TierFast or TierReasoning deterministically and strips any /deep or /fast prefix.
func ClassifyPrompt(raw string) (Tier, string) {
	trimmed := strings.TrimSpace(raw)
	lower := strings.ToLower(trimmed)

	if lower == "/deep" || strings.HasPrefix(lower, "/deep ") {
		return TierReasoning, strings.TrimSpace(trimmed[len("/deep"):])
	}
	if lower == "/fast" || strings.HasPrefix(lower, "/fast ") {
		return TierFast, strings.TrimSpace(trimmed[len("/fast"):])
	}

	if len([]rune(trimmed)) >= 400 || strings.Contains(trimmed, "```") {
		return TierReasoning, trimmed
	}
	for _, marker := range []string{"panic:", "traceback", "error:", "func ", "class ", "select "} {
		if strings.Contains(lower, marker) {
			return TierReasoning, trimmed
		}
	}
	for _, kw := range reasoningKeywords {
		if strings.Contains(lower, kw) {
			return TierReasoning, trimmed
		}
	}
	return TierFast, trimmed
}

// ErrAllProvidersInCooldown is returned when every configured provider is cooling down.
var ErrAllProvidersInCooldown = errors.New("all LLM providers are currently in cooldown")

type providerState struct {
	cfg           config.ProviderConfig
	cooldownUntil time.Time
	lastError     string
}

// Router manages OpenAI-compatible LLM calls with 429/5xx cooldowns and fallback.
type Router struct {
	mu          sync.Mutex
	providers   []*providerState
	httpClient  *http.Client
	callTimeout time.Duration
	nowFn       func() time.Time
}

// NewRouter creates a Router for the configured providers.
func NewRouter(providers []config.ProviderConfig, callTimeout time.Duration) *Router {
	if callTimeout <= 0 {
		callTimeout = 25 * time.Second
	}
	states := make([]*providerState, 0, len(providers))
	for _, p := range providers {
		states = append(states, &providerState{cfg: p})
	}
	return &Router{
		providers:   states,
		httpClient:  &http.Client{Timeout: callTimeout + 5*time.Second},
		callTimeout: callTimeout,
		nowFn:       time.Now,
	}
}

// ChatFirstHealthy tries available healthy providers in tier-preferred order for the initial step of a run.
func (r *Router) ChatFirstHealthy(ctx context.Context, tier Tier, messages []Message, tools []ToolDef) (*ChatResult, error) {
	candidates := r.healthyProviders(tier)
	if len(candidates) == 0 {
		return nil, r.cooldownErr()
	}

	var lastErr error
	for _, st := range candidates {
		res, err := r.callProvider(ctx, st, messages, tools)
		if err == nil {
			return res, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		return nil, r.cooldownErr()
	}
	return nil, lastErr
}

// ChatPinned executes a completion on a specific provider (used for subsequent tool steps within one run).
func (r *Router) ChatPinned(ctx context.Context, providerName string, messages []Message, tools []ToolDef) (*ChatResult, error) {
	st := r.findProvider(providerName)
	if st == nil {
		return nil, fmt.Errorf("provider %q not found", providerName)
	}
	return r.callProvider(ctx, st, messages, tools)
}

// Status returns a snapshot of every provider's health and cooldown state.
func (r *Router) Status() []ProviderStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.nowFn()
	out := make([]ProviderStatus, 0, len(r.providers))
	for _, st := range r.providers {
		out = append(out, ProviderStatus{
			Name:          st.cfg.Name,
			Model:         st.cfg.Model,
			Healthy:       !now.Before(st.cooldownUntil),
			CooldownUntil: st.cooldownUntil,
			LastError:     st.lastError,
		})
	}
	return out
}

func (r *Router) healthyProviders(tier Tier) []*providerState {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.nowFn()
	var out []*providerState
	for _, st := range r.providers {
		if !now.Before(st.cooldownUntil) {
			out = append(out, st)
		}
	}
	ranks := fastOrder
	if tier == TierReasoning {
		ranks = reasoningOrder
	}
	if tier != "" {
		sort.SliceStable(out, func(i, j int) bool {
			ri, oki := ranks[out[i].cfg.Name]
			if !oki {
				ri = 100
			}
			rj, okj := ranks[out[j].cfg.Name]
			if !okj {
				rj = 100
			}
			return ri < rj
		})
	}
	return out
}

func (r *Router) findProvider(name string) *providerState {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, st := range r.providers {
		if st.cfg.Name == name {
			return st
		}
	}
	return nil
}

func (r *Router) cooldownErr() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.nowFn()
	var soonest time.Duration
	for _, st := range r.providers {
		rem := st.cooldownUntil.Sub(now)
		if rem > 0 && (soonest == 0 || rem < soonest) {
			soonest = rem
		}
	}
	return fmt.Errorf("%w (next retry in %s)", ErrAllProvidersInCooldown, soonest.Round(time.Second))
}

func (r *Router) markCooldown(st *providerState, d time.Duration, errMsg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if d <= 0 {
		d = time.Duration(st.cfg.CooldownSec) * time.Second
	}
	st.cooldownUntil = r.nowFn().Add(d)
	st.lastError = errMsg
}

func (r *Router) clearError(st *providerState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st.lastError = ""
	st.cooldownUntil = time.Time{}
}

type chatCompletionReq struct {
	Model    string    `json:"model"`
	Messages []Message `json:"messages"`
	Tools    []ToolDef `json:"tools,omitempty"`
}

type chatCompletionResp struct {
	Choices []struct {
		Message struct {
			Role      string     `json:"role"`
			Content   string     `json:"content"`
			ToolCalls []ToolCall `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error,omitempty"`
}

func (r *Router) callProvider(ctx context.Context, st *providerState, messages []Message, tools []ToolDef) (*ChatResult, error) {
	payload := chatCompletionReq{
		Model:    st.cfg.Model,
		Messages: messages,
	}
	if len(tools) > 0 {
		payload.Tools = tools
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	endpoint := strings.TrimRight(st.cfg.BaseURL, "/") + "/chat/completions"

	const maxAttempts = 2
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(1200 * time.Millisecond):
			}
		}

		res, retryable, err := r.doAttempt(ctx, st, endpoint, body)
		if err == nil {
			r.clearError(st)
			return res, nil
		}
		lastErr = err
		if !retryable || ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

func (r *Router) doAttempt(ctx context.Context, st *providerState, endpoint string, body []byte) (*ChatResult, bool, error) {
	callCtx, cancel := context.WithTimeout(ctx, r.callTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, false, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+st.cfg.APIKey)

	resp, err := r.httpClient.Do(req)
	if err != nil {
		r.markCooldown(st, 0, err.Error())
		return nil, false, fmt.Errorf("%s request failed: %w", st.cfg.Name, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		r.markCooldown(st, 0, err.Error())
		return nil, false, fmt.Errorf("%s read response: %w", st.cfg.Name, err)
	}

	if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout {
		cd := parseRetryAfter(resp.Header.Get("Retry-After"), time.Duration(st.cfg.CooldownSec)*time.Second)
		msg := fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncate(string(respBytes), 200))
		r.markCooldown(st, cd, msg)
		return nil, true, fmt.Errorf("%s error: %s", st.cfg.Name, msg)
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		cd := parseRetryAfter(resp.Header.Get("Retry-After"), time.Duration(st.cfg.CooldownSec)*time.Second)
		msg := fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncate(string(respBytes), 200))
		r.markCooldown(st, cd, msg)
		return nil, false, fmt.Errorf("%s error: %s", st.cfg.Name, msg)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncate(string(respBytes), 200))
		r.markCooldown(st, 0, msg)
		return nil, false, fmt.Errorf("%s error: %s", st.cfg.Name, msg)
	}

	var parsed chatCompletionResp
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		r.markCooldown(st, 0, err.Error())
		return nil, false, fmt.Errorf("%s decode response: %w", st.cfg.Name, err)
	}
	if parsed.Error != nil {
		r.markCooldown(st, 0, parsed.Error.Message)
		return nil, false, fmt.Errorf("%s API error: %s", st.cfg.Name, parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		return nil, false, fmt.Errorf("%s returned empty choices", st.cfg.Name)
	}

	msg := parsed.Choices[0].Message
	return &ChatResult{
		Content:      strings.TrimSpace(msg.Content),
		ToolCalls:    msg.ToolCalls,
		ProviderName: st.cfg.Name,
		Model:        st.cfg.Model,
	}, false, nil
}

func parseRetryAfter(raw string, fallback time.Duration) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return fallback
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
