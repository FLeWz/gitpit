package ci

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// wakeup fans one LISTEN connection out to any number of waiting long-polls.
type wakeup struct {
	mu sync.Mutex
	ch chan struct{}
}

func newWakeup() *wakeup { return &wakeup{ch: make(chan struct{})} }

// C returns a channel closed at the next Broadcast.
func (w *wakeup) C() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ch
}

func (w *wakeup) Broadcast() {
	w.mu.Lock()
	close(w.ch)
	w.ch = make(chan struct{})
	w.mu.Unlock()
}

// Claim is a job handed to a runner together with its fresh CI_JOB_TOKEN (never stored in clear).
type Claim struct {
	Job   *JobRun
	Token string
}

// Claim atomically moves one matching pending job to running for rn. nil, nil = nothing available.
// Matching: job tags ⊆ runner tags, job executor ∈ runner executors, repo-scoped runners only take their repo's jobs.
func (s *Store) Claim(ctx context.Context, rn *Runner) (*Claim, error) {
	tok, hash := newToken("gpj_")
	var id int64
	err := s.DB.QueryRow(ctx, `WITH c AS (
			SELECT id FROM jobs WHERE status='pending' AND tags <@ $1::text[] AND executor = ANY($2::text[])
			  AND ($3::bigint IS NULL OR repo_id=$3)
			ORDER BY id FOR UPDATE SKIP LOCKED LIMIT 1)
		UPDATE jobs j SET status='running', runner_id=$4, token_hash=$5, started_at=now(), heartbeat_at=now(),
			trace_bytes=0, cancel_requested=false
		FROM c WHERE j.id=c.id RETURNING j.id`, rn.Tags, rn.Executors, rn.RepoID, rn.ID, hash).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	os.Remove(s.LogPath(id)) // a retried job starts with a clean log
	os.RemoveAll(s.artifactDir(id))
	j, err := scanJob(s.DB.QueryRow(ctx, `SELECT `+jobCols+` FROM jobs j WHERE id=$1`, id))
	if err != nil {
		return nil, err
	}
	s.markPipelineStarted(ctx, j.PipelineID)
	return &Claim{Job: j, Token: tok}, nil
}

// WaitClaim long-polls: it claims immediately if possible, else waits up to wait for NOTIFY gitpit_jobs.
func (s *Store) WaitClaim(ctx context.Context, rn *Runner, wait time.Duration) (*Claim, error) {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		ch := s.wake.C() // grab before claiming so a notify in between is not lost
		c, err := s.Claim(ctx, rn)
		if c != nil || err != nil {
			return c, err
		}
		fallback := time.NewTimer(10 * time.Second) // belt and braces against a lost notification
		select {
		case <-ch:
		case <-fallback.C:
		case <-deadline.C:
			fallback.Stop()
			return nil, nil
		case <-ctx.Done():
			fallback.Stop()
			return nil, ctx.Err()
		}
		fallback.Stop()
	}
}

// listen keeps one shared LISTEN connection and reconnects with backoff.
func (s *Store) listen(ctx context.Context) {
	for ctx.Err() == nil {
		err := s.listenOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		slog.Warn("ci listener lost, reconnecting", "err", err)
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}

func (s *Store) listenOnce(ctx context.Context) error {
	conn, err := pgx.ConnectConfig(ctx, s.DB.Config().ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	if _, err := conn.Exec(ctx, `LISTEN gitpit_jobs`); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, `LISTEN gitpit_pipelines`); err != nil {
		return err
	}
	s.wake.Broadcast() // may have missed notifications while disconnected
	s.kickTriggers()
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		if n.Channel == "gitpit_pipelines" {
			s.kickTriggers()
		} else {
			s.wake.Broadcast()
		}
	}
}

func (s *Store) kickTriggers() {
	select {
	case s.trigCh <- struct{}{}:
	default:
	}
}
