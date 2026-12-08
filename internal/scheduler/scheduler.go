package scheduler

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/oplify/oplify-agent/internal/agent"
	"github.com/oplify/oplify-agent/internal/store"
)

// Sender delivers proactive job output to a chat.
type Sender interface {
	SendText(ctx context.Context, chatID int64, text string) error
}

// Loop periodically checks SQLite for due scheduled jobs and runs them via the agent.
type Loop struct {
	store         *store.Store
	runner        *agent.Runner
	sender        Sender
	tick          time.Duration
	misfireWindow time.Duration
}

// NewLoop creates a scheduler loop.
func NewLoop(st *store.Store, runner *agent.Runner, sender Sender, tick, misfireWindow time.Duration) *Loop {
	if tick <= 0 {
		tick = 15 * time.Second
	}
	return &Loop{
		store:         st,
		runner:        runner,
		sender:        sender,
		tick:          tick,
		misfireWindow: misfireWindow,
	}
}

// Start runs the scheduler loop until ctx is cancelled.
func (l *Loop) Start(ctx context.Context) {
	ticker := time.NewTicker(l.tick)
	defer ticker.Stop()

	l.runOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			l.runOnce(ctx)
		}
	}
}

func (l *Loop) runOnce(ctx context.Context) {
	due, skipped, err := l.store.ClaimDueSchedules(ctx, time.Now(), l.misfireWindow)
	if err != nil {
		log.Printf("scheduler claim error: %v", err)
		return
	}
	if skipped > 0 {
		log.Printf("scheduler skipped %d misfired job(s) beyond window %s", skipped, l.misfireWindow)
	}

	for _, job := range due {
		j := job
		go func() {
			dedupKey := fmt.Sprintf("sched:%d:%d", j.ID, j.NextRunAt)
			reply, err := l.runner.Run(ctx, j.ChatID, "schedule", dedupKey, j.Prompt)
			if err != nil {
				log.Printf("scheduled job #%d failed: %v", j.ID, err)
				_ = l.sender.SendText(ctx, j.ChatID, fmt.Sprintf("Scheduled job #%d failed: %v", j.ID, err))
				return
			}
			if err := l.sender.SendText(ctx, j.ChatID, reply); err != nil {
				log.Printf("failed to send job #%d reply: %v", j.ID, err)
			}
		}()
	}
}
