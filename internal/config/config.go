package config

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// ProviderConfig defines an OpenAI-compatible LLM endpoint and model.
type ProviderConfig struct {
	Name        string `json:"name"`
	BaseURL     string `json:"base_url"`
	APIKey      string `json:"api_key"`
	Model       string `json:"model"`
	CooldownSec int    `json:"cooldown_sec"`
}

// EmailConfig holds outbound email settings (Resend HTTPS API or SMTP).
type EmailConfig struct {
	ResendAPIKey string
	EmailFrom    string
	EmailTo      string

	SMTPHost string
	SMTPPort int
	SMTPUser string
	SMTPPass string
}

// ResendEnabled returns true when Resend HTTPS delivery is configured.
func (e EmailConfig) ResendEnabled() bool {
	return e.ResendAPIKey != "" && e.EmailTo != ""
}

// SMTPEnabled returns true when SMTP delivery is configured.
func (e EmailConfig) SMTPEnabled() bool {
	return e.SMTPHost != "" && e.SMTPPort > 0 && e.SMTPUser != "" && e.SMTPPass != "" && e.EmailTo != ""
}

// Enabled returns true when either Resend or SMTP delivery is configured.
func (e EmailConfig) Enabled() bool {
	return e.ResendEnabled() || e.SMTPEnabled()
}

// Config holds all runtime settings for oplify-agent.
type Config struct {
	TelegramBotToken string
	AllowedUsers     map[int64]struct{}
	DBPath           string

	Providers []ProviderConfig

	BraveSearchAPIKey string
	TavilyAPIKey      string
	Email             EmailConfig

	MaxSteps           int
	MaxConcurrency     int
	CallTimeout        time.Duration
	RunTimeout         time.Duration
	MisfireWindow      time.Duration
	SchedulerTick      time.Duration
	MaxHistoryMessages int
}

// Load reads environment variables (optionally seeded from .env) into Config.
func Load(envFile string) (*Config, error) {
	if envFile != "" {
		if err := loadDotEnv(envFile); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("load env file: %w", err)
		}
	}

	token := strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN"))
	if token == "" {
		return nil, fmt.Errorf("TELEGRAM_BOT_TOKEN is required")
	}

	allowed, err := parseAllowedUsers(os.Getenv("TELEGRAM_ALLOWED_USERS"))
	if err != nil {
		return nil, err
	}
	if len(allowed) == 0 {
		return nil, fmt.Errorf("TELEGRAM_ALLOWED_USERS must contain at least one numeric Telegram user ID")
	}

	providers, err := loadProviders()
	if err != nil {
		return nil, err
	}

	dbPath := strings.TrimSpace(os.Getenv("DB_PATH"))
	if dbPath == "" {
		dbPath = "./agent.db"
	}

	return &Config{
		TelegramBotToken:   token,
		AllowedUsers:       allowed,
		DBPath:             dbPath,
		Providers:          providers,
		BraveSearchAPIKey:  strings.TrimSpace(os.Getenv("BRAVE_SEARCH_API_KEY")),
		TavilyAPIKey:       strings.TrimSpace(os.Getenv("TAVILY_API_KEY")),
		Email:              loadEmailConfig(),
		MaxSteps:           getEnvInt("MAX_STEPS", 4),
		MaxConcurrency:     getEnvInt("MAX_CONCURRENCY", 3),
		CallTimeout:        time.Duration(getEnvInt("CALL_TIMEOUT_SEC", 25)) * time.Second,
		RunTimeout:         time.Duration(getEnvInt("RUN_TIMEOUT_SEC", 90)) * time.Second,
		MisfireWindow:      time.Duration(getEnvInt("SCHEDULE_MISFIRE_WINDOW_SEC", 3600)) * time.Second,
		SchedulerTick:      time.Duration(getEnvInt("SCHEDULER_TICK_SEC", 15)) * time.Second,
		MaxHistoryMessages: getEnvInt("MAX_HISTORY_MESSAGES", 12),
	}, nil
}

func loadEmailConfig() EmailConfig {
	resendKey := strings.TrimSpace(os.Getenv("RESEND_API_KEY"))
	user := strings.TrimSpace(os.Getenv("SMTP_USER"))
	pass := strings.ReplaceAll(strings.TrimSpace(os.Getenv("SMTP_PASS")), " ", "")
	to := strings.TrimSpace(os.Getenv("EMAIL_TO"))
	if to == "" {
		to = user
	}
	from := strings.TrimSpace(os.Getenv("EMAIL_FROM"))
	if from == "" {
		if resendKey != "" {
			from = "Oplify Agent <onboarding@resend.dev>"
		} else {
			from = user
		}
	}
	return EmailConfig{
		ResendAPIKey: resendKey,
		EmailFrom:    from,
		EmailTo:      to,
		SMTPHost:     envOrDefault("SMTP_HOST", "smtp.gmail.com"),
		SMTPPort:     getEnvInt("SMTP_PORT", 587),
		SMTPUser:     user,
		SMTPPass:     pass,
	}
}

func loadProviders() ([]ProviderConfig, error) {
	if raw := strings.TrimSpace(os.Getenv("LLM_PROVIDERS_JSON")); raw != "" {
		var list []ProviderConfig
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			return nil, fmt.Errorf("parse LLM_PROVIDERS_JSON: %w", err)
		}
		var valid []ProviderConfig
		for _, p := range list {
			if strings.TrimSpace(p.APIKey) != "" && strings.TrimSpace(p.BaseURL) != "" && strings.TrimSpace(p.Model) != "" {
				if p.CooldownSec <= 0 {
					p.CooldownSec = 60
				}
				valid = append(valid, p)
			}
		}
		if len(valid) == 0 {
			return nil, fmt.Errorf("LLM_PROVIDERS_JSON has no valid entries with api_key, base_url, and model")
		}
		return valid, nil
	}

	var list []ProviderConfig
	if key := strings.TrimSpace(os.Getenv("GEMINI_API_KEY")); key != "" {
		model := envOrDefault("GEMINI_MODEL", "gemini-flash-lite-latest")
		list = append(list, ProviderConfig{
			Name:        "gemini",
			BaseURL:     "https://generativelanguage.googleapis.com/v1beta/openai",
			APIKey:      key,
			Model:       model,
			CooldownSec: 60,
		})
		fallbackModel := envOrDefault("GEMINI_FALLBACK_MODEL", "gemini-3.5-flash-lite")
		if fallbackModel != "" && fallbackModel != model {
			list = append(list, ProviderConfig{
				Name:        "gemini-fallback",
				BaseURL:     "https://generativelanguage.googleapis.com/v1beta/openai",
				APIKey:      key,
				Model:       fallbackModel,
				CooldownSec: 60,
			})
		}
	}
	if key := strings.TrimSpace(os.Getenv("GROQ_API_KEY")); key != "" {
		model := envOrDefault("GROQ_MODEL", "openai/gpt-oss-120b")
		list = append(list, ProviderConfig{
			Name:        "groq",
			BaseURL:     "https://api.groq.com/openai/v1",
			APIKey:      key,
			Model:       model,
			CooldownSec: 60,
		})
	}
	if key := strings.TrimSpace(os.Getenv("NVIDIA_API_KEY")); key != "" {
		model := envOrDefault("NVIDIA_MODEL", "nvidia/nemotron-3.5-lightning-30b-a3b")
		list = append(list, ProviderConfig{
			Name:        "nvidia",
			BaseURL:     "https://integrate.api.nvidia.com/v1",
			APIKey:      key,
			Model:       model,
			CooldownSec: 60,
		})
	}
	if key := strings.TrimSpace(os.Getenv("CLOUDFLARE_API_KEY")); key != "" {
		if acctID := strings.TrimSpace(os.Getenv("CLOUDFLARE_ACCOUNT_ID")); acctID != "" {
			model := envOrDefault("CLOUDFLARE_MODEL", "@cf/meta/llama-3.3-70b-instruct-fp8-fast")
			list = append(list, ProviderConfig{
				Name:        "cloudflare",
				BaseURL:     "https://api.cloudflare.com/client/v4/accounts/" + acctID + "/ai/v1",
				APIKey:      key,
				Model:       model,
				CooldownSec: 60,
			})
		}
	}
	if key := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")); key != "" {
		model := envOrDefault("OPENROUTER_MODEL", "openrouter/free")
		list = append(list, ProviderConfig{
			Name:        "openrouter",
			BaseURL:     "https://openrouter.ai/api/v1",
			APIKey:      key,
			Model:       model,
			CooldownSec: 60,
		})
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("at least one LLM provider key (GEMINI_API_KEY, GROQ_API_KEY, NVIDIA_API_KEY, CLOUDFLARE_API_KEY+CLOUDFLARE_ACCOUNT_ID, OPENROUTER_API_KEY, or LLM_PROVIDERS_JSON) is required")
	}
	return list, nil
}

func parseAllowedUsers(raw string) (map[int64]struct{}, error) {
	out := make(map[int64]struct{})
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid Telegram user ID %q: %w", part, err)
		}
		out[id] = struct{}{}
	}
	return out, nil
}

func loadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		v = strings.Trim(v, `"'`)
		if k != "" && os.Getenv(k) == "" {
			_ = os.Setenv(k, v)
		}
	}
	return scanner.Err()
}

func getEnvInt(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	val, err := strconv.Atoi(raw)
	if err != nil || val <= 0 {
		return fallback
	}
	return val
}

func envOrDefault(key, fallback string) string {
	if val := strings.TrimSpace(os.Getenv(key)); val != "" {
		return val
	}
	return fallback
}
