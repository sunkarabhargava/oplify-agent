package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/oplify/oplify-agent/internal/config"
	"github.com/oplify/oplify-agent/internal/llm"
	"github.com/oplify/oplify-agent/internal/store"
	"github.com/oplify/oplify-agent/internal/tools"
)

// ErrDuplicateEvent indicates an already-processed dedup key.
var ErrDuplicateEvent = errors.New("duplicate event")

// Runner orchestrates bounded multi-step agent runs with concurrency limits.
type Runner struct {
	store  *store.Store
	router *llm.Router
	tools  *tools.Registry
	cfg    *config.Config
	sem    chan struct{}
	nowFn  func() time.Time
}

// NewRunner creates an agent Runner.
func NewRunner(st *store.Store, rt *llm.Router, reg *tools.Registry, cfg *config.Config) *Runner {
	conc := cfg.MaxConcurrency
	if conc <= 0 {
		conc = 3
	}
	return &Runner{
		store:  st,
		router: rt,
		tools:  reg,
		cfg:    cfg,
		sem:    make(chan struct{}, conc),
		nowFn:  time.Now,
	}
}

// Run executes one bounded agent turn for chatID and returns the final reply text.
func (r *Runner) Run(ctx context.Context, chatID int64, triggerType, dedupKey, input string) (string, error) {
	tier, cleanInput := llm.ClassifyPrompt(input)
	if cleanInput == "" {
		return "Please include a prompt after /deep or /fast.", nil
	}

	if dedupKey != "" {
		isNew, err := r.store.CheckAndRecordDedup(ctx, dedupKey)
		if err != nil {
			return "", fmt.Errorf("dedup check: %w", err)
		}
		if !isNew {
			return "", ErrDuplicateEvent
		}
	}

	select {
	case r.sem <- struct{}{}:
		defer func() { <-r.sem }()
	case <-ctx.Done():
		return "", ctx.Err()
	}

	runCtx, cancel := context.WithTimeout(ctx, r.cfg.RunTimeout)
	defer cancel()

	runID, err := r.store.CreateRun(runCtx, chatID, triggerType)
	if err != nil {
		return "", fmt.Errorf("create run: %w", err)
	}

	var (
		modelUsed string
		stepsUsed int
	)
	finish := func(status string, runErr error) {
		errText := ""
		if runErr != nil {
			errText = runErr.Error()
		}
		_ = r.store.FinishRun(context.Background(), runID, modelUsed, status, stepsUsed, errText)
	}

	baseMsgs, err := r.buildMessages(runCtx, chatID, triggerType, cleanInput)
	if err != nil {
		finish("error", err)
		return "", err
	}
	msgs := append([]llm.Message(nil), baseMsgs...)

	if err := r.store.SaveMessage(runCtx, store.MessageRow{
		ChatID:  chatID,
		Role:    "user",
		Content: formatStoredInput(triggerType, cleanInput),
	}); err != nil {
		finish("error", err)
		return "", fmt.Errorf("save user message: %w", err)
	}

	toolDefs := r.tools.Definitions()
	var (
		pinnedProvider string
		toolLog        []string
	)

	for step := 0; step < r.cfg.MaxSteps; step++ {
		stepsUsed = step + 1
		var res *llm.ChatResult
		if step == 0 {
			res, err = r.router.ChatFirstHealthy(runCtx, tier, msgs, toolDefs)
			if err == nil {
				pinnedProvider = res.ProviderName
				modelUsed = fmt.Sprintf("%s/%s (%s)", res.ProviderName, res.Model, tier)
			}
		} else {
			res, err = r.router.ChatPinned(runCtx, pinnedProvider, msgs, toolDefs)
			if err != nil {
				// Pinned provider failed mid-turn; fall back cleanly using normalized tool summaries
				// so provider-specific tool_call metadata (e.g. thought_signature) doesn't break.
				msgs = buildFallbackMessages(baseMsgs, toolLog)
				res, err = r.router.ChatFirstHealthy(runCtx, tier, msgs, toolDefs)
				if err == nil {
					pinnedProvider = res.ProviderName
					modelUsed = fmt.Sprintf("%s/%s (%s)", res.ProviderName, res.Model, tier)
				}
			}
		}
		if err != nil {
			finish("error", err)
			return "", err
		}

		if len(res.ToolCalls) == 0 {
			reply := res.Content
			if reply == "" {
				reply = "Done."
			}
			_ = r.store.SaveMessage(runCtx, store.MessageRow{
				ChatID:  chatID,
				Role:    "assistant",
				Content: reply,
			})
			finish("ok", nil)
			return reply, nil
		}

		msgs = append(msgs, llm.Message{
			Role:      "assistant",
			Content:   res.Content,
			ToolCalls: res.ToolCalls,
		})

		for _, tc := range res.ToolCalls {
			out := r.tools.Execute(runCtx, chatID, tc.Function.Name, tc.Function.Arguments)
			toolLog = append(toolLog, fmt.Sprintf("- %s(%s) => %s", tc.Function.Name, tc.Function.Arguments, out))
			msgs = append(msgs, llm.Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Name:       tc.Function.Name,
				Content:    out,
			})
		}
	}

	// Step cap reached: request one final tool-less summary on the pinned provider.
	msgs = append(msgs, llm.Message{
		Role:    "user",
		Content: "Tool step limit reached. Summarize what you found concisely for the user.",
	})
	finalRes, err := r.router.ChatPinned(runCtx, pinnedProvider, msgs, nil)
	if err != nil {
		finish("max_steps", err)
		return "", fmt.Errorf("step limit reached and summary failed: %w", err)
	}
	reply := finalRes.Content
	if reply == "" {
		reply = "Reached the maximum step limit for this request."
	}
	_ = r.store.SaveMessage(runCtx, store.MessageRow{
		ChatID:  chatID,
		Role:    "assistant",
		Content: reply,
	})
	finish("ok", nil)
	return reply, nil
}

func (r *Runner) buildMessages(ctx context.Context, chatID int64, triggerType, input string) ([]llm.Message, error) {
	profiles, err := r.store.GetProfileMemories(ctx, chatID, 20)
	if err != nil {
		return nil, fmt.Errorf("load profile memories: %w", err)
	}
	history, err := r.store.RecentMessages(ctx, chatID, r.cfg.MaxHistoryMessages)
	if err != nil {
		return nil, fmt.Errorf("load history: %w", err)
	}

	var sys strings.Builder
	sys.WriteString("You are Oplify, a concise, reliable personal AI assistant running on a lightweight server.\n")
	fmt.Fprintf(&sys, "Current time: %s\n", r.nowFn().Format(time.RFC3339))
	sys.WriteString("Rules:\n")
	sys.WriteString("- Be direct and concise; verify facts with tools when needed instead of guessing.\n")
	sys.WriteString("- Use memory_save(kind='profile') for durable user facts/preferences and kind='note' for notes.\n")
	sys.WriteString("- Use schedule_job for reminders or recurring checks.\n")
	if len(profiles) > 0 {
		sys.WriteString("\nUser Profile:\n")
		for _, p := range profiles {
			fmt.Fprintf(&sys, "- %s\n", p.Content)
		}
	}

	msgs := make([]llm.Message, 0, len(history)+2)
	msgs = append(msgs, llm.Message{Role: "system", Content: sys.String()})
	for _, h := range history {
		if h.Role == "user" || h.Role == "assistant" {
			msgs = append(msgs, llm.Message{Role: h.Role, Content: h.Content})
		}
	}
	msgs = append(msgs, llm.Message{
		Role:    "user",
		Content: formatStoredInput(triggerType, input),
	})
	return msgs, nil
}

func formatStoredInput(triggerType, input string) string {
	if triggerType == "schedule" {
		return "[Scheduled Task] " + input
	}
	return input
}

func buildFallbackMessages(baseMsgs []llm.Message, toolLog []string) []llm.Message {
	out := append([]llm.Message(nil), baseMsgs...)
	if len(toolLog) == 0 {
		return out
	}
	summary := "The following tools already ran for the user's request above (do not repeat write/save/schedule calls that already succeeded):\n" + strings.Join(toolLog, "\n") + "\n\nPlease complete the response or run any remaining read-only steps."
	return append(out, llm.Message{Role: "user", Content: summary})
}
