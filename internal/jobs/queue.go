// Package jobs provides Edition's database-backed durable job queue.
//
// Jobs are claimed inside a transaction, with FOR UPDATE SKIP LOCKED on
// Postgres and SQLite's database write lock otherwise, so several workers can
// drain the queue without running the same row twice. A job whose handler fails is
// retried with exponential backoff and dead-lettered after five attempts.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/obra/edition/internal/db"
)

// Job kinds consumed by Edition's background pipeline.
const (
	KindHydrate         = "hydrate"
	KindEmbed           = "embed"
	KindStoryCluster    = "story_cluster"
	KindClusterOverview = "cluster_overview"
	KindTopicAssign     = "topic_assign"
	KindTopicDiscover   = "topic_discover"
	KindTopicBackfill   = "topic_backfill"
	KindRankRefresh     = "rank_refresh"
)

const (
	// maxAttempts is how many failed attempts a job gets before it is
	// dead-lettered with status 'failed'.
	maxAttempts = 5
	// retryBaseDelay is the first retry delay. It doubles after each failure.
	retryBaseDelay = time.Second
	// retryMaxDelay caps the exponential backoff.
	retryMaxDelay = time.Hour
	// idlePollInterval is how long an idle worker waits before polling again.
	idlePollInterval = 50 * time.Millisecond
	// bookkeepingTimeout bounds status writes made after a handler returns, so
	// a canceled handler context cannot leave a claimed job stuck in 'running'.
	bookkeepingTimeout = 10 * time.Second
	// queueErrorBackoff is how long a worker waits after an infrastructure
	// error before polling again, so a transient database outage does not spin.
	queueErrorBackoff = time.Second
)

// Queue is a database-backed job queue. It is safe for concurrent use.
type Queue struct {
	pool db.DB

	mu       sync.RWMutex
	handlers map[string]func(ctx context.Context, payload []byte) error
}

// NewQueue returns a queue backed by pool.
func NewQueue(pool db.DB) *Queue {
	return &Queue{
		pool:     pool,
		handlers: make(map[string]func(ctx context.Context, payload []byte) error),
	}
}

// Enqueue inserts a pending job. An empty dedupeKey is stored as SQL NULL, so
// it never collides with another job; a non-empty dedupeKey makes the insert
// idempotent through ON CONFLICT DO NOTHING.
func (q *Queue) Enqueue(ctx context.Context, kind, dedupeKey string, payload any) error {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal %s job payload: %w", kind, err)
	}
	_, err = q.pool.Exec(ctx, `
		INSERT INTO jobs (kind, dedupe_key, payload)
		VALUES ($1, NULLIF($2, ''), `+q.pool.Dialect().Cast("$3", "jsonb")+`)
		ON CONFLICT (dedupe_key) DO NOTHING`, kind, dedupeKey, string(encoded))
	if err != nil {
		return fmt.Errorf("enqueue %s job: %w", kind, err)
	}
	return nil
}

// Register installs the handler for a job kind, replacing any existing one.
// RunOnce treats a job kind with no handler as a handled failure.
func (q *Queue) Register(kind string, fn func(ctx context.Context, payload []byte) error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.handlers[kind] = fn
}

// handle looks up the handler registered for kind.
func (q *Queue) handle(kind string) (func(ctx context.Context, payload []byte) error, bool) {
	q.mu.RLock()
	defer q.mu.RUnlock()
	fn, ok := q.handlers[kind]
	return fn, ok
}

// claimedJob is one row claimed for execution.
type claimedJob struct {
	id      int64
	kind    string
	payload []byte
}

// claim locks the oldest runnable pending job, marks it running, and commits
// the claim transaction before the caller invokes the handler.
func (q *Queue) claim(ctx context.Context) (claimedJob, bool, error) {
	tx, err := q.pool.Begin(ctx)
	if err != nil {
		return claimedJob{}, false, fmt.Errorf("begin job claim: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var job claimedJob
	err = tx.QueryRow(ctx, `
		SELECT id, kind, payload
		FROM jobs
		WHERE status = 'pending' AND run_after <= now()
		ORDER BY id
		`+tx.Dialect().ForUpdateSkipLocked()+`
		LIMIT 1`).Scan(&job.id, &job.kind, &job.payload)
	if errors.Is(err, db.ErrNoRows) {
		return claimedJob{}, false, nil
	}
	if err != nil {
		return claimedJob{}, false, fmt.Errorf("claim pending job: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE jobs SET status = 'running' WHERE id = $1`, job.id); err != nil {
		return claimedJob{}, false, fmt.Errorf("mark job %d running: %w", job.id, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return claimedJob{}, false, fmt.Errorf("commit job %d claim: %w", job.id, err)
	}
	return job, true, nil
}

// RunOnce claims and runs at most one pending job. The bool reports whether a
// job was claimed. Handler failures are recorded on the job and reported as
// (true, nil); only claim or status-write infrastructure errors are returned.
func (q *Queue) RunOnce(ctx context.Context) (bool, error) {
	job, ok, err := q.claim(ctx)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}

	if err := q.invoke(ctx, job); err != nil {
		bookkeepingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bookkeepingTimeout)
		defer cancel()
		if err := q.recordFailure(bookkeepingCtx, job.id, err); err != nil {
			return false, err
		}
		return true, nil
	}

	bookkeepingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bookkeepingTimeout)
	defer cancel()
	if err := q.markDone(bookkeepingCtx, job.id); err != nil {
		return false, err
	}
	return true, nil
}

// invoke calls the registered handler for job outside the claim transaction.
func (q *Queue) invoke(ctx context.Context, job claimedJob) error {
	fn, ok := q.handle(job.kind)
	if !ok {
		return fmt.Errorf("no handler registered for job kind %q", job.kind)
	}
	return fn(ctx, job.payload)
}

// markDone records a successful job run.
func (q *Queue) markDone(ctx context.Context, id int64) error {
	if _, err := q.pool.Exec(ctx, `UPDATE jobs SET status = 'done', last_error = NULL WHERE id = $1`, id); err != nil {
		return fmt.Errorf("mark job %d done: %w", id, err)
	}
	return nil
}

// recordFailure records a failed attempt. The attempt count increments
// atomically; below maxAttempts the job returns to 'pending' with exponential
// backoff, and at maxAttempts it is dead-lettered as 'failed'.
func (q *Queue) recordFailure(ctx context.Context, id int64, cause error) error {
	d := q.pool.Dialect()
	maxParam := d.Cast("$3", "int")
	delay := "LEAST(" + d.Cast("$4", "double precision") + " * POWER(2, attempts), " +
		d.Cast("$5", "double precision") + ")"
	_, err := q.pool.Exec(ctx, `
		UPDATE jobs
		SET attempts = attempts + 1,
			last_error = $2,
			status = CASE WHEN attempts + 1 >= `+maxParam+` THEN 'failed' ELSE 'pending' END,
			run_after = CASE
				WHEN attempts + 1 >= `+maxParam+` THEN run_after
				ELSE `+d.AddSeconds("now()", delay)+`
			END
		WHERE id = $1`, id, cause.Error(), maxAttempts, retryBaseDelay.Seconds(), retryMaxDelay.Seconds())
	if err != nil {
		return fmt.Errorf("record failure for job %d: %w", id, err)
	}
	return nil
}

// Run drains the queue with workers concurrent goroutines. Jobs stranded in
// 'running' by a previous process are released first. A transient
// infrastructure error backs off that worker instead of stopping the queue,
// and Run returns nil when ctx is canceled.
func (q *Queue) Run(ctx context.Context, workers int) error {
	if workers < 1 {
		workers = 1
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if stale, err := q.RecoverStaleRunning(ctx); err != nil {
		slog.Warn("job queue: recover stale running jobs", "error", err)
	} else if stale > 0 {
		slog.Info("job queue: recovered stale running jobs", "count", stale)
	}

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for {
				ran, err := q.RunOnce(ctx)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					slog.Warn("job queue: infrastructure error", "error", err)
					select {
					case <-ctx.Done():
						return
					case <-time.After(queueErrorBackoff):
					}
					continue
				}
				if ran {
					continue
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(idlePollInterval):
				}
			}
		}()
	}
	wg.Wait()
	return nil
}

// PendingCount reports how many jobs are waiting to run.
func (q *Queue) PendingCount(ctx context.Context) (int64, error) {
	var count int64
	if err := q.pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE status = 'pending'`).Scan(&count); err != nil {
		return 0, fmt.Errorf("count pending jobs: %w", err)
	}
	return count, nil
}

// RecoverStaleRunning resets jobs stranded in 'running' by a crash or kill, so
// a fresh queue process runs them again. It returns how many rows were reset.
func (q *Queue) RecoverStaleRunning(ctx context.Context) (int64, error) {
	tag, err := q.pool.Exec(ctx, `
		UPDATE jobs
		SET status = 'pending', run_after = now()
		WHERE status = 'running'`)
	if err != nil {
		return 0, fmt.Errorf("recover stale running jobs: %w", err)
	}
	return tag.RowsAffected(), nil
}
