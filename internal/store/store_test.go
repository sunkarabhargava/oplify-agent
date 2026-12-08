package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestStoreMemoriesAndFTS(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()

	if _, err := s.SaveMemory(ctx, 100, "profile", "Lives in Hyderabad and uses OCI Always Free"); err != nil {
		t.Fatalf("save profile: %v", err)
	}
	if _, err := s.SaveMemory(ctx, 100, "note", "Telegram bot runs on Go 1.24 with SQLite WAL"); err != nil {
		t.Fatalf("save note: %v", err)
	}
	if _, err := s.SaveMemory(ctx, 200, "note", "Other user secret note"); err != nil {
		t.Fatalf("save other chat note: %v", err)
	}

	profiles, err := s.GetProfileMemories(ctx, 100, 10)
	if err != nil || len(profiles) != 1 {
		t.Fatalf("expected 1 profile memory, got %d (err=%v)", len(profiles), err)
	}

	// Punctuation-heavy query should not break FTS5 syntax and should isolate by chat_id.
	hits, err := s.SearchMemories(ctx, 100, `SQLite: "WAL" (OCI) -secret?`, 10)
	if err != nil {
		t.Fatalf("search memories: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("expected 2 hits for chat 100, got %d", len(hits))
	}
	for _, h := range hits {
		if h.ChatID != 100 {
			t.Fatalf("leaked memory from chat %d", h.ChatID)
		}
	}
}

func TestClaimDueSchedulesMisfireAndRecurring(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "sched.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()

	now := time.Unix(1_700_000_000, 0)
	// 1) Due 5 minutes ago -> within 1h misfire window -> should run
	if _, err := s.CreateSchedule(ctx, 1, "oneoff-valid", now.Add(-5*time.Minute), 0); err != nil {
		t.Fatal(err)
	}
	// 2) Due 3 hours ago -> beyond 1h misfire window -> should be skipped and disabled
	if _, err := s.CreateSchedule(ctx, 1, "oneoff-stale", now.Add(-3*time.Hour), 0); err != nil {
		t.Fatal(err)
	}
	// 3) Recurring every 30m, last due 2h ago -> skipped this tick, next_run_at advanced into future
	if _, err := s.CreateSchedule(ctx, 1, "recurring-stale", now.Add(-2*time.Hour), 1800); err != nil {
		t.Fatal(err)
	}
	// 4) Recurring every 30m, due 1m ago -> should run and advance +30m
	if _, err := s.CreateSchedule(ctx, 1, "recurring-valid", now.Add(-1*time.Minute), 1800); err != nil {
		t.Fatal(err)
	}

	due, skipped, err := s.ClaimDueSchedules(ctx, now, time.Hour)
	if err != nil {
		t.Fatalf("claim due: %v", err)
	}
	if len(due) != 2 {
		t.Fatalf("expected 2 due schedules, got %d", len(due))
	}
	if skipped != 2 {
		t.Fatalf("expected 2 skipped schedules, got %d", skipped)
	}

	// Verify active schedules remaining: only the two recurring ones, both with next_run_at > now.
	active, err := s.ListSchedules(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 2 {
		t.Fatalf("expected 2 remaining active schedules, got %d", len(active))
	}
	for _, sc := range active {
		if sc.NextRunAt <= now.Unix() {
			t.Fatalf("recurring schedule %s not advanced into future: %d <= %d", sc.Prompt, sc.NextRunAt, now.Unix())
		}
	}
}
