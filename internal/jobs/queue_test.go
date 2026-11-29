package jobs

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"

	"github.com/obra/edition/internal/db"
)

// jobUpdateCount counts UPDATEs on jobs for the SQLite transient-failure
// trigger. It lives in Go so a rolled-back transaction cannot undo it.
var jobUpdateCount atomic.Int64

func init() {
	sqlite.MustRegisterScalarFunction("edition_test_count_job_update", 0,
		func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
			return jobUpdateCount.Add(1), nil
		})
}

// queueTestPayload is a simple JSON payload used to prove round-tripping and
// to label jobs so handlers can identify which row they ran.
type queueTestPayload struct {
	Label string `json:"label"`
	Value int    `json:"value,omitempty"`
}

// testContext returns a bounded context so a wedged queue fails the test
// instead of hanging until the suite timeout.
func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func mustEnqueue(t *testing.T, q *Queue, ctx context.Context, kind, dedupeKey string, payload any) {
	t.Helper()
	if err := q.Enqueue(ctx, kind, dedupeKey, payload); err != nil {
		t.Fatalf("Enqueue(%q, dedupe %q): %v", kind, dedupeKey, err)
	}
}

// TestEnqueueDedupePayloadAndPendingCount covers dedupe-key conflicts, NULL
// dedupe keys, payload round-tripping, and PendingCount.
func TestEnqueueDedupePayloadAndPendingCount(t *testing.T) {
	pool := db.NewTestPool(t)
	q := NewQueue(pool)
	ctx := testContext(t)

	first := queueTestPayload{Label: "article-1", Value: 42}
	mustEnqueue(t, q, ctx, KindEmbed, "article:1", first)
	// A conflicting dedupe key is ignored, even with a different payload.
	mustEnqueue(t, q, ctx, KindEmbed, "article:1", queueTestPayload{Label: "duplicate", Value: 99})
	// Empty dedupe keys store NULL and never conflict with each other.
	mustEnqueue(t, q, ctx, KindEmbed, "", queueTestPayload{Label: "no-dedupe-1", Value: 1})
	mustEnqueue(t, q, ctx, KindHydrate, "", queueTestPayload{Label: "no-dedupe-2", Value: 2})

	pending, err := q.PendingCount(ctx)
	if err != nil {
		t.Fatalf("PendingCount: %v", err)
	}
	if pending != 3 {
		t.Fatalf("PendingCount = %d, want 3", pending)
	}

	var withKey int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE dedupe_key = 'article:1'`).Scan(&withKey); err != nil {
		t.Fatalf("count rows with dedupe key: %v", err)
	}
	if withKey != 1 {
		t.Fatalf("rows with dedupe_key 'article:1' = %d, want 1", withKey)
	}

	var nullKey int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE dedupe_key IS NULL`).Scan(&nullKey); err != nil {
		t.Fatalf("count rows with NULL dedupe key: %v", err)
	}
	if nullKey != 2 {
		t.Fatalf("rows with NULL dedupe_key = %d, want 2", nullKey)
	}

	var raw string
	if err := pool.QueryRow(ctx, `SELECT payload FROM jobs WHERE dedupe_key = 'article:1'`).Scan(&raw); err != nil {
		t.Fatalf("read payload: %v", err)
	}
	var got queueTestPayload
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("unmarshal payload %s: %v", raw, err)
	}
	if got != first {
		t.Fatalf("payload round-trip = %+v, want %+v", got, first)
	}

	// Only pending rows count.
	if _, err := pool.Exec(ctx, `UPDATE jobs SET status = 'done' WHERE id = (SELECT min(id) FROM jobs WHERE dedupe_key IS NULL)`); err != nil {
		t.Fatalf("mark one job done: %v", err)
	}
	pending, err = q.PendingCount(ctx)
	if err != nil {
		t.Fatalf("PendingCount after done row: %v", err)
	}
	if pending != 2 {
		t.Fatalf("PendingCount after done row = %d, want 2", pending)
	}
}

// TestRunOnceSuccessAndNoPendingJob covers the success path and the empty
// queue path, including the handler receiving the exact stored payload.
func TestRunOnceSuccessAndNoPendingJob(t *testing.T) {
	pool := db.NewTestPool(t)
	q := NewQueue(pool)
	ctx := testContext(t)

	want := queueTestPayload{Label: "hydrate-1", Value: 7}
	received := make(chan queueTestPayload, 1)
	q.Register(KindHydrate, func(ctx context.Context, payload []byte) error {
		var got queueTestPayload
		if err := json.Unmarshal(payload, &got); err != nil {
			return fmt.Errorf("unmarshal handler payload: %w", err)
		}
		received <- got
		return nil
	})
	mustEnqueue(t, q, ctx, KindHydrate, "", want)

	ran, err := q.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !ran {
		t.Fatal("RunOnce = false, want true for a pending job")
	}
	select {
	case got := <-received:
		if got != want {
			t.Fatalf("handler payload = %+v, want %+v", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handler was not invoked")
	}

	var status string
	var lastErrorNull bool
	if err := pool.QueryRow(ctx, `SELECT status, last_error IS NULL FROM jobs`).Scan(&status, &lastErrorNull); err != nil {
		t.Fatalf("read finished job: %v", err)
	}
	if status != "done" {
		t.Fatalf("job status = %q, want done", status)
	}
	if !lastErrorNull {
		t.Fatal("job last_error is not NULL after success")
	}

	ran, err = q.RunOnce(ctx)
	if err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}
	if ran {
		t.Fatal("second RunOnce = true, want false with no pending job")
	}
}

// TestRunOnceUnknownKindRecorded proves a job without a handler is recorded as
// a handled failure instead of silently disappearing or being retried forever.
func TestRunOnceUnknownKindRecorded(t *testing.T) {
	pool := db.NewTestPool(t)
	q := NewQueue(pool)
	ctx := testContext(t)

	mustEnqueue(t, q, ctx, "kind_without_handler", "", queueTestPayload{Label: "orphan"})

	ran, err := q.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !ran {
		t.Fatal("RunOnce = false, want true for a pending job")
	}

	var attempts int
	var status, lastError string
	if err := pool.QueryRow(ctx, `SELECT attempts, status, COALESCE(last_error, '') FROM jobs`).Scan(&attempts, &status, &lastError); err != nil {
		t.Fatalf("read failed job: %v", err)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
	if status != "pending" {
		t.Fatalf("status = %q, want pending after first failure", status)
	}
	if !strings.Contains(lastError, "no handler") || !strings.Contains(lastError, "kind_without_handler") {
		t.Fatalf("last_error = %q, want a descriptive no-handler error", lastError)
	}
}

// TestConcurrentSkipLockedClaims proves two workers claim distinct jobs with
// FOR UPDATE SKIP LOCKED rather than blocking or double-running one job.
func TestConcurrentSkipLockedClaims(t *testing.T) {
	pool := db.NewTestPool(t)
	q := NewQueue(pool)
	ctx := testContext(t)

	labels := []string{"concurrent-a", "concurrent-b"}
	for _, label := range labels {
		mustEnqueue(t, q, ctx, KindEmbed, "", queueTestPayload{Label: label})
	}

	// Map each payload label to its real database id so handlers can record
	// exactly which queue rows ran.
	idByLabel := make(map[string]int64, len(labels))
	rows, err := pool.Query(ctx, `SELECT id, payload->>'label' FROM jobs`)
	if err != nil {
		t.Fatalf("query job ids: %v", err)
	}
	for rows.Next() {
		var (
			id    int64
			label string
		)
		if err := rows.Scan(&id, &label); err != nil {
			rows.Close()
			t.Fatalf("scan job id: %v", err)
		}
		idByLabel[label] = id
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate job ids: %v", err)
	}
	if len(idByLabel) != len(labels) {
		t.Fatalf("found %d job ids for %d labels", len(idByLabel), len(labels))
	}

	var (
		mu       sync.Mutex
		executed = make(map[int64]int)
	)
	started := make(chan struct{}, len(labels))
	release := make(chan struct{})
	q.Register(KindEmbed, func(ctx context.Context, payload []byte) error {
		var p queueTestPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return fmt.Errorf("unmarshal handler payload: %w", err)
		}
		mu.Lock()
		executed[idByLabel[p.Label]]++
		mu.Unlock()
		started <- struct{}{}
		<-release
		return nil
	})

	type runResult struct {
		ran bool
		err error
	}
	results := make(chan runResult, len(labels))
	for range labels {
		go func() {
			ran, err := q.RunOnce(ctx)
			results <- runResult{ran: ran, err: err}
		}()
	}

	bothStarted := true
	for range labels {
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			bothStarted = false
		}
		if !bothStarted {
			break
		}
	}
	close(release)
	if !bothStarted {
		t.Fatal("both jobs did not run concurrently; second claim waited instead of skipping the locked row")
	}

	for range labels {
		select {
		case res := <-results:
			if res.err != nil {
				t.Fatalf("concurrent RunOnce: %v", res.err)
			}
			if !res.ran {
				t.Fatal("concurrent RunOnce = false, want true")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("concurrent RunOnce did not finish")
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(executed) != len(labels) {
		t.Fatalf("executed %d distinct jobs, want %d: %v", len(executed), len(labels), executed)
	}
	for id, times := range executed {
		if times != 1 {
			t.Fatalf("job %d executed %d times, want 1", id, times)
		}
	}

	var done int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE status = 'done'`).Scan(&done); err != nil {
		t.Fatalf("count done jobs: %v", err)
	}
	if done != int64(len(labels)) {
		t.Fatalf("done jobs = %d, want %d", done, len(labels))
	}
}

// TestRetryBackoffAndDeadLetter covers failure recording, exponential backoff,
// the fifth-attempt dead letter, and that dead-lettered jobs never run again.
func TestRetryBackoffAndDeadLetter(t *testing.T) {
	pool := db.NewTestPool(t)
	q := NewQueue(pool)
	ctx := testContext(t)

	var calls atomic.Int32
	q.Register(KindEmbed, func(ctx context.Context, payload []byte) error {
		calls.Add(1)
		return errors.New("boom: embedding provider unavailable")
	})
	mustEnqueue(t, q, ctx, KindEmbed, "", queueTestPayload{Label: "retry-me"})

	var id int64
	if err := pool.QueryRow(ctx, `SELECT id FROM jobs`).Scan(&id); err != nil {
		t.Fatalf("read job id: %v", err)
	}

	for attempt := 1; attempt <= 4; attempt++ {
		ran, err := q.RunOnce(ctx)
		if err != nil {
			t.Fatalf("attempt %d RunOnce: %v", attempt, err)
		}
		if !ran {
			t.Fatalf("attempt %d RunOnce = false, want true", attempt)
		}

		var (
			attempts   int
			status     string
			lastError  string
			runAfterUp bool
		)
		if err := pool.QueryRow(ctx,
			`SELECT attempts, status, COALESCE(last_error, ''), run_after > now() FROM jobs WHERE id = $1`, id,
		).Scan(&attempts, &status, &lastError, &runAfterUp); err != nil {
			t.Fatalf("read job after attempt %d: %v", attempt, err)
		}
		if attempts != attempt {
			t.Fatalf("attempts after attempt %d = %d, want %d", attempt, attempts, attempt)
		}
		if status != "pending" {
			t.Fatalf("status after attempt %d = %q, want pending", attempt, status)
		}
		if !strings.Contains(lastError, "boom") {
			t.Fatalf("last_error after attempt %d = %q, want handler error", attempt, lastError)
		}
		if !runAfterUp {
			t.Fatalf("run_after after attempt %d is not in the future", attempt)
		}

		if attempt <= 2 {
			var delay float64
			if err := pool.QueryRow(ctx, `SELECT `+pool.Dialect().EpochSeconds("run_after")+` - `+pool.Dialect().EpochSeconds("now()")+` FROM jobs WHERE id = $1`, id).Scan(&delay); err != nil {
				t.Fatalf("read backoff delay after attempt %d: %v", attempt, err)
			}
			if attempt == 1 && (delay < 0.5 || delay > 1.5) {
				t.Fatalf("first retry delay = %.2fs, want about 1s", delay)
			}
			if attempt == 2 && delay < 1.5 {
				t.Fatalf("second retry delay = %.2fs, want about 2s (exponential backoff)", delay)
			}
		}

		// Release the backoff so the next attempt is claimable immediately.
		if _, err := pool.Exec(ctx, `UPDATE jobs SET run_after = now() WHERE id = $1`, id); err != nil {
			t.Fatalf("force run_after after attempt %d: %v", attempt, err)
		}
	}

	ran, err := q.RunOnce(ctx)
	if err != nil {
		t.Fatalf("fifth attempt RunOnce: %v", err)
	}
	if !ran {
		t.Fatal("fifth attempt RunOnce = false, want true")
	}

	var attempts int
	var status, lastError string
	if err := pool.QueryRow(ctx, `SELECT attempts, status, COALESCE(last_error, '') FROM jobs WHERE id = $1`, id).Scan(&attempts, &status, &lastError); err != nil {
		t.Fatalf("read dead-lettered job: %v", err)
	}
	if attempts != 5 {
		t.Fatalf("attempts = %d, want 5", attempts)
	}
	if status != "failed" {
		t.Fatalf("status = %q, want failed after fifth failure", status)
	}
	if !strings.Contains(lastError, "boom") {
		t.Fatalf("last_error = %q, want handler error", lastError)
	}

	// A dead-lettered job must not run again even if its run_after is forced back.
	if _, err := pool.Exec(ctx, `UPDATE jobs SET run_after = now() WHERE id = $1`, id); err != nil {
		t.Fatalf("force run_after on failed job: %v", err)
	}
	ran, err = q.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce after dead letter: %v", err)
	}
	if ran {
		t.Fatal("RunOnce = true after dead letter, want false")
	}
	if got := calls.Load(); got != 5 {
		t.Fatalf("handler calls = %d, want 5", got)
	}
}

// TestRunWorkersProcessAllAndStopOnCancel covers the worker pool draining a
// backlog exactly once each and shutting down cleanly on context cancellation.
func TestRunWorkersProcessAllAndStopOnCancel(t *testing.T) {
	pool := db.NewTestPool(t)
	q := NewQueue(pool)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	const jobCount = 6
	for i := 0; i < jobCount; i++ {
		mustEnqueue(t, q, ctx, KindHydrate, "", queueTestPayload{Label: fmt.Sprintf("worker-job-%d", i), Value: i})
	}

	var (
		mu   sync.Mutex
		seen = make(map[string]int)
	)
	done := make(chan string, jobCount)
	q.Register(KindHydrate, func(ctx context.Context, payload []byte) error {
		var p queueTestPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return fmt.Errorf("unmarshal handler payload: %w", err)
		}
		mu.Lock()
		seen[p.Label]++
		mu.Unlock()
		done <- p.Label
		return nil
	})

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	runErr := make(chan error, 1)
	go func() {
		runErr <- q.Run(runCtx, 3)
	}()

	completed := make(map[string]int, jobCount)
	timeout := time.After(20 * time.Second)
	for i := 0; i < jobCount; i++ {
		select {
		case label := <-done:
			completed[label]++
		case <-timeout:
			t.Fatalf("only %d of %d jobs completed before timeout", i, jobCount)
		}
	}
	stop()

	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Run returned error after cancellation: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after context cancellation")
	}

	for i := 0; i < jobCount; i++ {
		label := fmt.Sprintf("worker-job-%d", i)
		if completed[label] != 1 {
			t.Fatalf("handler completed %q %d times, want 1", label, completed[label])
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != jobCount {
		t.Fatalf("handled %d distinct jobs, want %d: %v", len(seen), jobCount, seen)
	}
	for label, times := range seen {
		if times != 1 {
			t.Fatalf("handler saw %q %d times, want 1", label, times)
		}
	}

	var doneRows int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE status = 'done'`).Scan(&doneRows); err != nil {
		t.Fatalf("count done jobs: %v", err)
	}
	if doneRows != jobCount {
		t.Fatalf("done jobs = %d, want %d", doneRows, jobCount)
	}
}

// TestRecoverStaleRunningResetsStrandedJobs proves a job stranded in
// 'running' by a crash returns to the queue, while finished jobs stay put.
func TestRecoverStaleRunningResetsStrandedJobs(t *testing.T) {
	pool := db.NewTestPool(t)
	q := NewQueue(pool)
	ctx := testContext(t)

	for _, label := range []string{"stranded", "done", "failed"} {
		mustEnqueue(t, q, ctx, KindHydrate, "recover-"+label, queueTestPayload{Label: label})
	}
	if _, err := pool.Exec(ctx, `
		UPDATE jobs SET status = 'running', run_after = `+pool.Dialect().AddSeconds("now()", "3600")+`
		WHERE dedupe_key = 'recover-stranded'`); err != nil {
		t.Fatalf("mark job running: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE jobs SET status = 'done' WHERE dedupe_key = 'recover-done'`); err != nil {
		t.Fatalf("mark job done: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE jobs SET status = 'failed' WHERE dedupe_key = 'recover-failed'`); err != nil {
		t.Fatalf("mark job failed: %v", err)
	}

	recovered, err := q.RecoverStaleRunning(ctx)
	if err != nil {
		t.Fatalf("RecoverStaleRunning: %v", err)
	}
	if recovered != 1 {
		t.Fatalf("RecoverStaleRunning = %d, want 1", recovered)
	}

	var (
		status   string
		runnable bool
	)
	if err := pool.QueryRow(ctx, `
		SELECT status, run_after <= now() FROM jobs WHERE dedupe_key = 'recover-stranded'`,
	).Scan(&status, &runnable); err != nil {
		t.Fatalf("read recovered job: %v", err)
	}
	if status != "pending" {
		t.Errorf("recovered job status = %q, want pending", status)
	}
	if !runnable {
		t.Error("recovered job run_after is in the future, want it runnable now")
	}

	for key, want := range map[string]string{"recover-done": "done", "recover-failed": "failed"} {
		if err := pool.QueryRow(ctx, `SELECT status FROM jobs WHERE dedupe_key = $1`, key).Scan(&status); err != nil {
			t.Fatalf("read %s job: %v", key, err)
		}
		if status != want {
			t.Errorf("%s job status = %q, want %q", key, status, want)
		}
	}
}

// TestRunRecoversAfterTransientInfrastructureError proves one failed claim or
// status write backs off instead of permanently stopping the queue.
func TestRunRecoversAfterTransientInfrastructureError(t *testing.T) {
	pool := db.NewTestPool(t)
	q := NewQueue(pool)
	ctx := testContext(t)

	const jobCount = 2
	for i := 0; i < jobCount; i++ {
		mustEnqueue(t, q, ctx, KindHydrate, "", queueTestPayload{
			Label: fmt.Sprintf("survive-%d", i),
			Value: i,
		})
	}

	// Fail exactly one UPDATE on jobs, the mark-running step of the first
	// claim, then allow every later write. The counter must survive the
	// aborted transaction, unlike a table row: Postgres uses a sequence, and
	// SQLite calls a Go function that counts in memory.
	statements := []string{
		`CREATE SEQUENCE fail_once_seq`,
		`CREATE FUNCTION fail_once_jobs_update() RETURNS trigger AS $$
		BEGIN
			IF nextval('fail_once_seq') = 1 THEN
				RAISE EXCEPTION 'simulated transient database failure';
			END IF;
			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql`,
		`CREATE TRIGGER fail_once_jobs_update BEFORE UPDATE ON jobs
		 FOR EACH ROW EXECUTE FUNCTION fail_once_jobs_update()`,
	}
	if pool.Dialect() == db.SQLite {
		jobUpdateCount.Store(0)
		statements = []string{
			`CREATE TRIGGER fail_once_jobs_update BEFORE UPDATE ON jobs
			 WHEN edition_test_count_job_update() = 1
			 BEGIN SELECT RAISE(ABORT, 'simulated transient database failure'); END`,
		}
	}
	for _, statement := range statements {
		if _, err := pool.Exec(ctx, statement); err != nil {
			t.Fatalf("install transient failure trigger: %v\nSQL: %s", err, statement)
		}
	}

	var (
		mu      sync.Mutex
		handled = make(map[string]int, jobCount)
	)
	done := make(chan string, jobCount)
	q.Register(KindHydrate, func(ctx context.Context, payload []byte) error {
		var p queueTestPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return fmt.Errorf("unmarshal handler payload: %w", err)
		}
		mu.Lock()
		handled[p.Label]++
		mu.Unlock()
		done <- p.Label
		return nil
	})

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	runErr := make(chan error, 1)
	go func() {
		runErr <- q.Run(runCtx, 1)
	}()

	timeout := time.After(30 * time.Second)
	for i := 0; i < jobCount; i++ {
		select {
		case <-done:
		case <-timeout:
			t.Fatalf("only %d of %d jobs ran after the transient error", i, jobCount)
		}
	}
	stop()

	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Run returned error after a transient infrastructure error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after context cancellation")
	}

	mu.Lock()
	defer mu.Unlock()
	for i := 0; i < jobCount; i++ {
		label := fmt.Sprintf("survive-%d", i)
		if handled[label] != 1 {
			t.Errorf("handler ran %q %d times, want 1", label, handled[label])
		}
	}

	var doneRows int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE status = 'done'`).Scan(&doneRows); err != nil {
		t.Fatalf("count done jobs: %v", err)
	}
	if doneRows != jobCount {
		t.Errorf("done jobs = %d, want %d", doneRows, jobCount)
	}
}
