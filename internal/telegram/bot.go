package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/oplify/oplify-agent/internal/agent"
	"github.com/oplify/oplify-agent/internal/format"
	"github.com/oplify/oplify-agent/internal/llm"
	"github.com/oplify/oplify-agent/internal/store"
)

const offsetKVKey = "telegram_update_offset"

// Bot operates a long-polling Telegram Bot API loop with user allowlisting.
type Bot struct {
	token        string
	baseURL      string
	allowedUsers map[int64]struct{}
	store        *store.Store
	router       *llm.Router
	runner       *agent.Runner
	pollClient   *http.Client
	sendClient   *http.Client
}

// NewBot constructs a Telegram Bot client.
func NewBot(token string, allowedUsers map[int64]struct{}, st *store.Store, rt *llm.Router, runner *agent.Runner) *Bot {
	return &Bot{
		token:        token,
		baseURL:      "https://api.telegram.org/bot" + token,
		allowedUsers: allowedUsers,
		store:        st,
		router:       rt,
		runner:       runner,
		pollClient:   &http.Client{Timeout: 45 * time.Second},
		sendClient:   &http.Client{Timeout: 15 * time.Second},
	}
}

type updateResp struct {
	OK     bool     `json:"ok"`
	Result []update `json:"result"`
}

type update struct {
	UpdateID int64    `json:"update_id"`
	Message  *message `json:"message"`
}

type message struct {
	MessageID int64  `json:"message_id"`
	From      *user  `json:"from"`
	Chat      chat   `json:"chat"`
	Text      string `json:"text"`
}

type user struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
}

type chat struct {
	ID int64 `json:"id"`
}

// Start runs the long-polling loop until ctx is cancelled.
func (b *Bot) Start(ctx context.Context) {
	var offset int64
	if raw, ok, err := b.store.GetKV(ctx, offsetKVKey); err == nil && ok {
		if parsed, parseErr := strconv.ParseInt(raw, 10, 64); parseErr == nil {
			offset = parsed
		}
	}

	for {
		if ctx.Err() != nil {
			return
		}
		updates, err := b.getUpdates(ctx, offset)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("telegram getUpdates error: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
			continue
		}

		for _, u := range updates {
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
				_ = b.store.SetKV(ctx, offsetKVKey, strconv.FormatInt(offset, 10))
			}
			if u.Message == nil || u.Message.From == nil || strings.TrimSpace(u.Message.Text) == "" {
				continue
			}
			if _, ok := b.allowedUsers[u.Message.From.ID]; !ok {
				log.Printf("ignored unauthorized Telegram user id=%d username=%s", u.Message.From.ID, u.Message.From.Username)
				continue
			}

			msg := u.Message
			go b.handleMessage(ctx, msg)
		}
	}
}

func (b *Bot) handleMessage(ctx context.Context, msg *message) {
	text := strings.TrimSpace(msg.Text)
	if strings.HasPrefix(text, "/") {
		if handled := b.handleSlashCommand(ctx, msg.Chat.ID, text); handled {
			return
		}
	}

	typingCtx, stopTyping := context.WithCancel(ctx)
	defer stopTyping()
	go func() {
		_ = b.sendChatAction(typingCtx, msg.Chat.ID, "typing")
		ticker := time.NewTicker(4 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-typingCtx.Done():
				return
			case <-ticker.C:
				_ = b.sendChatAction(typingCtx, msg.Chat.ID, "typing")
			}
		}
	}()

	dedupKey := fmt.Sprintf("tg:%d:%d", msg.Chat.ID, msg.MessageID)
	reply, err := b.runner.Run(ctx, msg.Chat.ID, "telegram", dedupKey, text)
	stopTyping()

	if errors.Is(err, agent.ErrDuplicateEvent) {
		return
	}
	if err != nil {
		log.Printf("agent error for chat %d: %v", msg.Chat.ID, err)
		_ = b.SendText(ctx, msg.Chat.ID, formatUserError(err))
		return
	}
	if err := b.SendText(ctx, msg.Chat.ID, reply); err != nil {
		log.Printf("telegram send error for chat %d: %v", msg.Chat.ID, err)
	}
}

func (b *Bot) handleSlashCommand(ctx context.Context, chatID int64, text string) bool {
	cmd := strings.Fields(text)[0]
	cmd, _, _ = strings.Cut(cmd, "@")

	switch cmd {
	case "/start", "/help":
		help := "### Oplify Agent Ready\n- `/deep <prompt>` — Force strongest reasoning model\n- `/fast <prompt>` — Force fast lightweight model\n- `/status` — Show LLM provider health\n- `/jobs` — List active scheduled jobs\n- `/clear` — Clear conversation history (keeps memories & jobs)"
		_ = b.SendText(ctx, chatID, help)
		return true

	case "/status":
		var sb strings.Builder
		sb.WriteString("### LLM Provider Status\n")
		for _, st := range b.router.Status() {
			if st.Healthy {
				fmt.Fprintf(&sb, "- **%s** (`%s`): healthy\n", st.Name, st.Model)
			} else {
				rem := time.Until(st.CooldownUntil).Round(time.Second)
				fmt.Fprintf(&sb, "- **%s** (`%s`): cooldown (%s) — %s\n", st.Name, st.Model, rem, st.LastError)
			}
		}
		_ = b.SendText(ctx, chatID, sb.String())
		return true

	case "/jobs":
		jobs, err := b.store.ListSchedules(ctx, chatID)
		if err != nil {
			_ = b.SendText(ctx, chatID, fmt.Sprintf("Failed to list jobs: %v", err))
			return true
		}
		if len(jobs) == 0 {
			_ = b.SendText(ctx, chatID, "No active scheduled jobs.")
			return true
		}
		var sb strings.Builder
		sb.WriteString("### Active Jobs\n")
		for _, j := range jobs {
			next := time.Unix(j.NextRunAt, 0).Format(time.RFC3339)
			if j.IntervalSec > 0 {
				fmt.Fprintf(&sb, "- **#%d** (every %dm, next `%s`): %s\n", j.ID, j.IntervalSec/60, next, j.Prompt)
			} else {
				fmt.Fprintf(&sb, "- **#%d** (once at `%s`): %s\n", j.ID, next, j.Prompt)
			}
		}
		_ = b.SendText(ctx, chatID, sb.String())
		return true

	case "/clear":
		if err := b.store.ClearMessages(ctx, chatID); err != nil {
			_ = b.SendText(ctx, chatID, fmt.Sprintf("Failed to clear history: %v", err))
			return true
		}
		_ = b.SendText(ctx, chatID, "Conversation history cleared. Saved memories and schedules remain intact.")
		return true
	}
	return false
}

func (b *Bot) getUpdates(ctx context.Context, offset int64) ([]update, error) {
	url := fmt.Sprintf("%s/getUpdates?timeout=30&offset=%d", b.baseURL, offset)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.pollClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}
	var parsed updateResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	if !parsed.OK {
		return nil, errors.New("telegram API returned ok=false")
	}
	return parsed.Result, nil
}

// SendText sends formatted Markdown as Telegram HTML to chatID, falling back to plain text if needed.
func (b *Bot) SendText(ctx context.Context, chatID int64, text string) error {
	for _, chunk := range SplitMessage(text, 3400) {
		formatted := format.MarkdownToTelegramHTML(chunk)
		if len([]rune(formatted)) <= 4096 {
			status, err := b.postMessage(ctx, map[string]any{
				"chat_id":                  chatID,
				"text":                     formatted,
				"parse_mode":               "HTML",
				"disable_web_page_preview": true,
			})
			if err == nil {
				continue
			}
			if status != http.StatusBadRequest {
				return err
			}
		}

		// Plain-text fallback guarantees delivery even if HTML entities/tags overflow or get rejected.
		if _, err := b.postMessage(ctx, map[string]any{
			"chat_id":                  chatID,
			"text":                     chunk,
			"disable_web_page_preview": true,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (b *Bot) postMessage(ctx context.Context, body map[string]any) (int, error) {
	payload, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL+"/sendMessage", bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.sendClient.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, fmt.Errorf("sendMessage HTTP %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}

func (b *Bot) sendChatAction(ctx context.Context, chatID int64, action string) error {
	payload, _ := json.Marshal(map[string]any{
		"chat_id": chatID,
		"action":  action,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL+"/sendChatAction", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.sendClient.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return nil
}

func formatUserError(err error) string {
	msg := err.Error()
	if strings.Contains(msg, "HTTP 503") || strings.Contains(msg, "UNAVAILABLE") {
		return "The model is temporarily busy (HTTP 503). Please try again in a moment."
	}
	if strings.Contains(msg, "cooldown") || strings.Contains(msg, "HTTP 429") {
		return "Free model rate limit reached temporarily. Please retry shortly (check /status)."
	}
	if len(msg) > 220 {
		msg = msg[:220] + "..."
	}
	return "Error: " + msg
}

// SplitMessage splits s into chunks of at most maxRunes runes, preferring newline boundaries.
func SplitMessage(s string, maxRunes int) []string {
	if s == "" {
		return []string{"(empty)"}
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return []string{s}
	}
	var chunks []string
	for len(runes) > 0 {
		if len(runes) <= maxRunes {
			chunks = append(chunks, string(runes))
			break
		}
		cut := maxRunes
		for i := maxRunes - 1; i > maxRunes/2; i-- {
			if runes[i] == '\n' {
				cut = i + 1
				break
			}
		}
		chunks = append(chunks, strings.TrimSpace(string(runes[:cut])))
		runes = runes[cut:]
	}
	return chunks
}
