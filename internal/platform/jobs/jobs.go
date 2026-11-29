package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/omni/ride/internal/platform/db"
)

type Handler func(ctx context.Context, payload json.RawMessage) error

type Options struct {
	RunAt       time.Time
	MaxAttempts int
}

type Queue struct {
	pool     *db.Pool
	mu       sync.RWMutex
	handlers map[string]Handler
	wake     chan struct{}
}

func New(pool *db.Pool) *Queue {
	return &Queue{pool: pool, handlers: map[string]Handler{}, wake: make(chan struct{}, 1)}
}

func (q *Queue) Register(kind string, h Handler) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.handlers[kind] = h
}

func (q *Queue) Enqueue(ctx context.Context, kind string, payload any, opts Options) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	runAt := opts.RunAt
	if runAt.IsZero() {
		runAt = time.Now()
	}
	attempts := opts.MaxAttempts
	if attempts == 0 {
		attempts = 5
	}
	_, err = q.pool.Exec(ctx,
		`INSERT INTO jobs (kind, payload, run_at, max_attempts) VALUES ($1, $2, $3, $4)`,
		kind, raw, runAt, attempts)
	if err != nil {
		return err
	}
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return nil
}

// Run polls for due jobs until ctx is cancelled. Jobs are claimed with SKIP LOCKED, so any number of workers can run.
func (q *Queue) Run(ctx context.Context, concurrency int) {
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q.loop(ctx)
		}()
	}
	wg.Wait()
}

func (q *Queue) loop(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		for {
			ran, err := q.runOne(ctx)
			if err != nil && ctx.Err() == nil {
				slog.Error("job poll failed", "err", err)
			}
			if !ran {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-q.wake:
		}
	}
}

type claimed struct {
	id          int64
	kind        string
	payload     json.RawMessage
	attempts    int
	maxAttempts int
}

func (q *Queue) runOne(ctx context.Context) (bool, error) {
	j, err := q.claim(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	q.mu.RLock()
	h := q.handlers[j.kind]
	q.mu.RUnlock()

	var runErr error
	if h == nil {
		runErr = fmt.Errorf("no handler for job kind %q", j.kind)
	} else {
		runErr = q.invoke(ctx, h, j.payload)
	}
	return true, q.finish(ctx, j, runErr)
}

func (q *Queue) invoke(ctx context.Context, h Handler, payload json.RawMessage) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	jobCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	return h(jobCtx, payload)
}

func (q *Queue) claim(ctx context.Context) (*claimed, error) {
	var j claimed
	err := q.pool.QueryRow(ctx, `
		UPDATE jobs SET status = 'running', attempts = attempts + 1, locked_at = now()
		WHERE id = (
			SELECT id FROM jobs
			WHERE (status = 'pending' AND run_at <= now())
			   OR (status = 'running' AND locked_at < now() - interval '5 minutes')
			ORDER BY run_at
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		RETURNING id, kind, payload, attempts, max_attempts`).
		Scan(&j.id, &j.kind, &j.payload, &j.attempts, &j.maxAttempts)
	if err != nil {
		return nil, err
	}
	return &j, nil
}

func (q *Queue) finish(ctx context.Context, j *claimed, runErr error) error {
	if runErr == nil {
		_, err := q.pool.Exec(ctx, `UPDATE jobs SET status = 'done', finished_at = now(), last_error = NULL WHERE id = $1`, j.id)
		return err
	}
	slog.Warn("job failed", "kind", j.kind, "id", j.id, "attempt", j.attempts, "err", runErr)
	if j.attempts >= j.maxAttempts {
		_, err := q.pool.Exec(ctx, `UPDATE jobs SET status = 'dead', finished_at = now(), last_error = $2 WHERE id = $1`, j.id, runErr.Error())
		return err
	}
	delay := backoff(j.attempts)
	_, err := q.pool.Exec(ctx,
		`UPDATE jobs SET status = 'pending', run_at = now() + $2::interval, last_error = $3 WHERE id = $1`,
		j.id, fmt.Sprintf("%d seconds", int(delay.Seconds())), runErr.Error())
	return err
}

func backoff(attempt int) time.Duration {
	d := time.Duration(1<<min(attempt, 8)) * 5 * time.Second
	return min(d, 15*time.Minute)
}

type Task struct {
	Name     string
	Interval time.Duration
	Run      func(ctx context.Context) error
}

// RunScheduled runs each task on its interval. A Postgres advisory lock keeps a task single-flight across instances.
func RunScheduled(ctx context.Context, pool *db.Pool, tasks []Task) {
	var wg sync.WaitGroup
	for i, t := range tasks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(t.Interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					runLocked(ctx, pool, int64(7_000_000+i), t)
				}
			}
		}()
	}
	wg.Wait()
}

func runLocked(ctx context.Context, pool *db.Pool, lockID int64, t Task) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return
	}
	defer conn.Release()

	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, lockID).Scan(&got); err != nil || !got {
		return
	}
	defer func() { _, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, lockID) }()

	if err := t.Run(ctx); err != nil && ctx.Err() == nil {
		slog.Error("scheduled task failed", "task", t.Name, "err", err)
	}
}
