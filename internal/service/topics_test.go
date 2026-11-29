package service_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/obra/edition/internal/db"
	"github.com/obra/edition/internal/jobs"
	"github.com/obra/edition/internal/service"
)

type recordingEnqueuer struct {
	mu   sync.Mutex
	jobs []enqueuedJob
	err  error
}

type enqueuedJob struct {
	kind      string
	dedupeKey string
	payload   any
}

func (e *recordingEnqueuer) Enqueue(_ context.Context, kind string, dedupeKey string, payload any) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err != nil {
		return e.err
	}
	e.jobs = append(e.jobs, enqueuedJob{kind: kind, dedupeKey: dedupeKey, payload: payload})
	return nil
}

func (e *recordingEnqueuer) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.jobs)
}

func TestTopicServiceCustomCRUDAndBackfillEnqueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := db.NewTestPool(t)
	enqueuer := &recordingEnqueuer{}
	svc := service.NewTopicService(pool, enqueuer)

	if _, err := svc.CreateTopic(ctx, "   ", "prompt"); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("CreateTopic blank name error = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.CreateTopic(ctx, "Keyboards", "   "); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("CreateTopic blank prompt error = %v, want ErrInvalidInput", err)
	}

	first, err := svc.CreateTopic(ctx, "Mechanical Keyboards", "Split ergonomic keyboards and QMK firmware.")
	if err != nil {
		t.Fatalf("CreateTopic first: %v", err)
	}
	if first.Source != "manual" || first.Prompt != "Split ergonomic keyboards and QMK firmware." || first.Slug == "" {
		t.Fatalf("first topic = %+v, want manual source, prompt, and slug", first)
	}
	if enqueuer.count() != 1 || enqueuer.jobs[0].kind != jobs.KindTopicBackfill {
		t.Fatalf("enqueued jobs after create = %+v, want 1 topic_backfill", enqueuer.jobs)
	}

	// Duplicate name produces a unique slug rather than failing.
	second, err := svc.CreateTopic(ctx, "Mechanical Keyboards", "Another keyboard prompt.")
	if err != nil {
		t.Fatalf("CreateTopic second same name: %v", err)
	}
	if second.Slug == first.Slug {
		t.Fatalf("second slug %q collided with first %q", second.Slug, first.Slug)
	}

	// Updating only the name does not re-enqueue backfill; updating prompt does.
	renamed := "Split Keyboards"
	updated, err := svc.UpdateTopic(ctx, first.ID, service.TopicUpdate{Name: &renamed})
	if err != nil {
		t.Fatalf("UpdateTopic rename: %v", err)
	}
	if updated.Name != renamed {
		t.Fatalf("updated name = %q, want %q", updated.Name, renamed)
	}
	if enqueuer.count() != 2 {
		t.Fatalf("enqueue count after rename-only = %d, want 2 (no extra backfill)", enqueuer.count())
	}

	newPrompt := "Split ergonomic keyboards, ZMK wireless firmware, and low-profile switches."
	reprompted, err := svc.UpdateTopic(ctx, first.ID, service.TopicUpdate{Prompt: &newPrompt})
	if err != nil {
		t.Fatalf("UpdateTopic prompt: %v", err)
	}
	if reprompted.Prompt != newPrompt || reprompted.Description != newPrompt {
		t.Fatalf("reprompted = %+v, want updated prompt and description", reprompted)
	}
	if enqueuer.count() != 3 {
		t.Fatalf("enqueue count after prompt update = %d, want 3", enqueuer.count())
	}

	// Seed an auto-discovered topic and verify UpdateTopic/DeleteTopic reject it.
	var autoID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO topics (slug, name, description, source, status)
		VALUES ('auto-ai', 'AI', 'Auto topic', 'auto', 'active')
		RETURNING id`).Scan(&autoID); err != nil {
		t.Fatalf("seed auto topic: %v", err)
	}
	if _, err := svc.UpdateTopic(ctx, autoID, service.TopicUpdate{Name: &renamed}); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("UpdateTopic on auto topic error = %v, want ErrInvalidInput", err)
	}
	if err := svc.DeleteTopic(ctx, autoID); !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("DeleteTopic on auto topic error = %v, want ErrInvalidInput", err)
	}

	// Seed topic feedback and verify DeleteTopic cleans both topic and feedback.
	if _, err := pool.Exec(ctx,
		`INSERT INTO feedback (target_type, target_id, value) VALUES ('topic', $1, 1)`, first.ID); err != nil {
		t.Fatalf("seed topic feedback: %v", err)
	}
	if err := svc.DeleteTopic(ctx, first.ID); err != nil {
		t.Fatalf("DeleteTopic: %v", err)
	}
	if err := svc.DeleteTopic(ctx, first.ID); !errors.Is(err, service.ErrNotFound) {
		t.Fatalf("second DeleteTopic error = %v, want ErrNotFound", err)
	}
	var feedbackCount int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM feedback WHERE target_type = 'topic' AND target_id = $1`, first.ID).Scan(&feedbackCount); err != nil {
		t.Fatalf("count feedback: %v", err)
	}
	if feedbackCount != 0 {
		t.Fatalf("topic feedback count after delete = %d, want 0", feedbackCount)
	}

	// Verify real jobs.Queue coalesces rapid prompt edits while a backfill is
	// pending and propagates enqueue errors instead of swallowing them.
	realQueue := jobs.NewQueue(pool)
	realSvc := service.NewTopicService(pool, realQueue)
	coalesced, err := realSvc.CreateTopic(ctx, "Rust Async", "Rust async runtime internals.")
	if err != nil {
		t.Fatalf("CreateTopic with real queue: %v", err)
	}
	editedPrompt := "Rust async runtimes, Tokio internals, and io_uring."
	if _, err := realSvc.UpdateTopic(ctx, coalesced.ID, service.TopicUpdate{Prompt: &editedPrompt}); err != nil {
		t.Fatalf("UpdateTopic rapid prompt edit: %v", err)
	}
	var pendingBackfills int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM jobs WHERE kind = $1 AND status = 'pending' AND `+pool.Dialect().Cast("(payload->>'topic_id')", "bigint")+` = $2`,
		jobs.KindTopicBackfill, coalesced.ID).Scan(&pendingBackfills); err != nil {
		t.Fatalf("count pending backfills: %v", err)
	}
	if pendingBackfills != 1 {
		t.Fatalf("pending backfills after rapid prompt edit = %d, want 1", pendingBackfills)
	}

	failingEnqueuer := &recordingEnqueuer{err: errors.New("queue offline")}
	failingSvc := service.NewTopicService(pool, failingEnqueuer)
	if _, err := failingSvc.CreateTopic(ctx, "Failing Queue", "Should surface enqueue failure."); err == nil {
		t.Fatal("CreateTopic with failing enqueuer returned nil error, want error")
	}
}
