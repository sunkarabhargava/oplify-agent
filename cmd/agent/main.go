package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/oplify/oplify-agent/internal/agent"
	"github.com/oplify/oplify-agent/internal/config"
	"github.com/oplify/oplify-agent/internal/llm"
	"github.com/oplify/oplify-agent/internal/scheduler"
	"github.com/oplify/oplify-agent/internal/store"
	"github.com/oplify/oplify-agent/internal/telegram"
	"github.com/oplify/oplify-agent/internal/tools"
)

func main() {
	envFile := os.Getenv("ENV_FILE")
	if envFile == "" {
		envFile = ".env"
	}
	cfg, err := config.Load(envFile)
	if err != nil {
		log.Fatalf("config error: %v", err)
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("store error: %v", err)
	}
	defer st.Close()

	router := llm.NewRouter(cfg.Providers, cfg.CallTimeout)
	registry := tools.NewRegistry(st, cfg.BraveSearchAPIKey, cfg.TavilyAPIKey)
	registry.SetEmail(cfg.Email)
	runner := agent.NewRunner(st, router, registry, cfg)
	bot := telegram.NewBot(cfg.TelegramBotToken, cfg.AllowedUsers, st, router, runner)
	sched := scheduler.NewLoop(st, runner, bot, cfg.SchedulerTick, cfg.MisfireWindow)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Periodically prune old dedup keys to keep SQLite small.
	go func() {
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = st.PruneDedup(ctx, 7*24*time.Hour)
			}
		}
	}()

	go sched.Start(ctx)

	log.Printf("oplify-agent started (providers=%d, max_steps=%d, concurrency=%d)",
		len(cfg.Providers), cfg.MaxSteps, cfg.MaxConcurrency)
	bot.Start(ctx)
	log.Println("oplify-agent shut down cleanly")
}
