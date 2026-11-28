package ci

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
)

// Run blocks until ctx ends: LISTEN loop, trigger processing, scheduler tick, daily retention cleanup.
func (s *Store) Run(ctx context.Context) {
	go s.listen(ctx)
	tick, daily := time.NewTicker(s.TickEvery), time.NewTicker(24*time.Hour)
	defer tick.Stop()
	defer daily.Stop()
	s.ProcessTriggers(ctx)
	s.Tick(ctx)
	s.Cleanup(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.trigCh:
			s.ProcessTriggers(ctx)
		case <-tick.C:
			s.ProcessTriggers(ctx) // safety net for a missed NOTIFY
			s.Tick(ctx)
		case <-daily.C:
			s.Cleanup(ctx)
		}
	}
}

// Tick runs the runner-lost watchdog and re-evaluates every active pipeline.
func (s *Store) Tick(ctx context.Context) {
	if err := s.watchdog(ctx); err != nil {
		slog.Error("ci watchdog", "err", err)
	}
	rows, err := s.DB.Query(ctx, `SELECT id FROM pipelines WHERE status IN ('created','pending','running')`)
	if err != nil {
		slog.Error("ci tick", "err", err)
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if err := s.Eval(ctx, id); err != nil {
			slog.Error("ci eval", "pipeline", id, "err", err)
		}
	}
}

// watchdog fails (or requeues, when retries remain) running jobs without a recent heartbeat.
func (s *Store) watchdog(ctx context.Context) error {
	rows, err := s.DB.Query(ctx, `UPDATE jobs SET
			status         = CASE WHEN retry_count < retry_max THEN 'pending' ELSE 'failed' END,
			failure_reason = CASE WHEN retry_count < retry_max THEN '' ELSE 'runner_lost' END,
			retry_count    = CASE WHEN retry_count < retry_max THEN retry_count+1 ELSE retry_count END,
			runner_id      = CASE WHEN retry_count < retry_max THEN NULL ELSE runner_id END,
			started_at     = CASE WHEN retry_count < retry_max THEN NULL ELSE started_at END,
			finished_at    = CASE WHEN retry_count < retry_max THEN NULL ELSE now() END,
			token_hash = NULL, heartbeat_at = CASE WHEN retry_count < retry_max THEN NULL ELSE heartbeat_at END
		WHERE status='running' AND heartbeat_at < now() - make_interval(secs => $1)
		RETURNING pipeline_id, status`, s.LostAfter.Seconds())
	if err != nil {
		return err
	}
	seen := map[int64]bool{}
	requeued := false
	for rows.Next() {
		var pid int64
		var st string
		if err := rows.Scan(&pid, &st); err != nil {
			rows.Close()
			return err
		}
		seen[pid] = true
		requeued = requeued || st == Pending
	}
	rows.Close()
	if rows.Err() != nil {
		return rows.Err()
	}
	if requeued {
		s.DB.Exec(ctx, `SELECT pg_notify('gitpit_jobs','')`)
	}
	for pid := range seen {
		if err := s.Eval(ctx, pid); err != nil {
			return err
		}
	}
	return nil
}

type evalJob struct {
	id           int64
	status       string
	allowFailure bool
}

// Eval promotes/skips created jobs of one pipeline (stage order, needs, when, allow_failure) and
// recomputes the pipeline status. Safe to call any time, from any instance.
func (s *Store) Eval(ctx context.Context, pipelineID int64) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var cur string
	if err := tx.QueryRow(ctx, `SELECT status FROM pipelines WHERE id=$1 FOR UPDATE`, pipelineID).Scan(&cur); errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT id, name, stage_idx, status, "when", needs, allow_failure FROM jobs WHERE pipeline_id=$1 ORDER BY id`, pipelineID)
	if err != nil {
		return err
	}
	var plan []PlannedJob
	statuses := map[string]string{}
	byName := map[string]*evalJob{}
	for rows.Next() {
		var pj PlannedJob
		var e evalJob
		if err := rows.Scan(&e.id, &pj.Name, &pj.StageIndex, &e.status, &pj.When, &pj.Needs, &pj.AllowFailure); err != nil {
			rows.Close()
			return err
		}
		e.allowFailure = pj.AllowFailure
		plan = append(plan, pj)
		statuses[pj.Name] = e.status
		byName[pj.Name] = &e
	}
	rows.Close()
	if rows.Err() != nil {
		return rows.Err()
	}
	if len(plan) == 0 {
		return nil // config-error pipelines have no jobs and are already final
	}
	promoted := 0
	for { // skips can cascade, so iterate until stable
		ready, skipped := Resolve(plan, statuses)
		if len(ready)+len(skipped) == 0 {
			break
		}
		for _, grp := range []struct {
			names  []string
			status string
		}{{ready, Pending}, {skipped, Skipped}} {
			for _, n := range grp.names {
				if _, err := tx.Exec(ctx, `UPDATE jobs SET status=$2, finished_at = CASE WHEN $2='skipped' THEN now() END WHERE id=$1 AND status='created'`,
					byName[n].id, grp.status); err != nil {
					return err
				}
				statuses[n], byName[n].status = grp.status, grp.status
			}
		}
		promoted += len(ready)
	}
	all := make([]evalJob, 0, len(byName))
	for _, e := range byName {
		all = append(all, *e)
	}
	st := pipelineStatus(all)
	if _, err := tx.Exec(ctx, `UPDATE pipelines SET status=$2,
			started_at  = CASE WHEN started_at IS NULL AND $2 <> 'pending' THEN now() ELSE started_at END,
			finished_at = CASE WHEN $2 IN ('success','failed','canceled','skipped') THEN COALESCE(finished_at, now()) END
		WHERE id=$1`, pipelineID, st); err != nil {
		return err
	}
	if promoted > 0 {
		if _, err := tx.Exec(ctx, `SELECT pg_notify('gitpit_jobs','')`); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// pipelineStatus derives the pipeline status from its jobs (after promotion/skipping settled).
func pipelineStatus(jobs []evalJob) string {
	var pending, running, done, failed, canceled, blocking, skipped int
	for _, j := range jobs {
		switch j.status {
		case Pending:
			pending++
		case Running:
			running++
		case Failed:
			done++
			if !j.allowFailure {
				failed++
			}
		case Canceled:
			done++
			canceled++
		case Skipped:
			skipped++
		case Success:
			done++
		case Manual:
			if !j.allowFailure {
				blocking++
			}
		}
	}
	switch {
	case running > 0 || (pending > 0 && done > 0):
		return Running
	case pending > 0:
		return Pending
	case failed > 0:
		return Failed
	case canceled > 0:
		return Canceled
	case blocking > 0:
		return Manual // created jobs behind a blocking manual job wait for someone to play it
	case done == 0 && skipped > 0:
		return Skipped
	}
	return Success
}

// ReportStatus handles a runner's PATCH /jobs/{id}: heartbeat (running) or final status.
// cancel reports the cancel flag. ErrConflict = the job no longer belongs to this runner.
func (s *Store) ReportStatus(ctx context.Context, runnerID, jobID int64, status string, exit *int) (cancel bool, err error) {
	if status != Running && status != Success && status != Failed && status != Canceled {
		return false, fmt.Errorf("%w: status %q", ErrInvalid, status)
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var cur string
	var owner *int64
	var retryCount, retryMax int
	var pid int64
	err = tx.QueryRow(ctx, `SELECT status, runner_id, cancel_requested, retry_count, retry_max, pipeline_id FROM jobs WHERE id=$1 FOR UPDATE`, jobID).
		Scan(&cur, &owner, &cancel, &retryCount, &retryMax, &pid)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, err
	}
	if owner == nil || *owner != runnerID {
		return false, ErrConflict
	}
	if cur == Canceled && status == Canceled {
		return true, nil // server already canceled it; idempotent
	}
	if cur != Running {
		return false, ErrConflict
	}
	if status == Running {
		_, err = tx.Exec(ctx, `UPDATE jobs SET heartbeat_at=now() WHERE id=$1`, jobID)
		if err != nil {
			return false, err
		}
		return cancel, tx.Commit(ctx)
	}
	if status == Failed && retryCount < retryMax && !cancel {
		_, err = tx.Exec(ctx, `UPDATE jobs SET status='pending', retry_count=retry_count+1, runner_id=NULL, token_hash=NULL,
			heartbeat_at=NULL, started_at=NULL, exit_code=NULL, trace_bytes=0 WHERE id=$1`, jobID)
		if err == nil {
			_, err = tx.Exec(ctx, `SELECT pg_notify('gitpit_jobs','')`)
		}
	} else {
		reason := ""
		if status == Failed {
			reason = "script_failure"
		}
		_, err = tx.Exec(ctx, `UPDATE jobs SET status=$2, exit_code=$3, failure_reason=$4, finished_at=now(), token_hash=NULL WHERE id=$1`,
			jobID, status, exit, reason)
	}
	if err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	s.forgetSecrets(jobID)
	if status == Success && s.Registry != nil {
		go s.publishImages(context.WithoutCancel(ctx), jobID)
	}
	return cancel, s.Eval(ctx, pid)
}

func (s *Store) markPipelineStarted(ctx context.Context, pid int64) {
	s.DB.Exec(ctx, `UPDATE pipelines SET status='running', started_at=COALESCE(started_at, now()) WHERE id=$1 AND status IN ('created','pending')`, pid)
}

// CancelJob cancels a not-yet-running job at once; a running one gets the cancel flag and its runner kills it.
func (s *Store) CancelJob(ctx context.Context, jobID int64) error {
	var pid int64
	err := s.DB.QueryRow(ctx, `UPDATE jobs SET
			cancel_requested = true,
			status      = CASE WHEN status='running' THEN status ELSE 'canceled' END,
			finished_at = CASE WHEN status='running' THEN finished_at ELSE now() END
		WHERE id=$1 AND status IN ('created','pending','manual','running') RETURNING pipeline_id`, jobID).Scan(&pid)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return s.Eval(ctx, pid)
}

// CancelPipeline cancels every unfinished job (running ones via the cancel flag).
func (s *Store) CancelPipeline(ctx context.Context, pipelineID int64) error {
	tag, err := s.DB.Exec(ctx, `UPDATE jobs SET
			cancel_requested = true,
			status      = CASE WHEN status='running' THEN status ELSE 'canceled' END,
			finished_at = CASE WHEN status='running' THEN finished_at ELSE now() END
		WHERE pipeline_id=$1 AND status IN ('created','pending','manual','running')`, pipelineID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return s.Eval(ctx, pipelineID)
}

// reset puts finished jobs (selected by cond, args after $1=pipeline id) back to created so the scheduler reruns
// them, and un-skips the jobs behind them.
func (s *Store) reset(ctx context.Context, pipelineID int64, cond string, args ...any) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `UPDATE jobs SET status = CASE WHEN "when"='manual' THEN 'manual' ELSE 'created' END,
			runner_id=NULL, token_hash=NULL, exit_code=NULL, failure_reason='', cancel_requested=false, heartbeat_at=NULL,
			started_at=NULL, finished_at=NULL, trace_bytes=0, retry_count=0, has_artifacts=false
		WHERE pipeline_id=$1 AND (status='skipped' OR (status IN ('failed','canceled','success') AND `+cond+`)) RETURNING id`,
		append([]any{pipelineID}, args...)...)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if rows.Err() != nil {
		return rows.Err()
	}
	if _, err := tx.Exec(ctx, `UPDATE pipelines SET status='running', finished_at=NULL WHERE id=$1`, pipelineID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	for _, id := range ids {
		os.Remove(s.LogPath(id))
		os.RemoveAll(s.artifactDir(id))
	}
	return s.Eval(ctx, pipelineID)
}

// RetryJob reruns one finished job (and what was skipped behind it).
func (s *Store) RetryJob(ctx context.Context, jobID int64) error {
	var pid int64
	if err := s.DB.QueryRow(ctx, `SELECT pipeline_id FROM jobs WHERE id=$1 AND status IN ('failed','canceled','success')`, jobID).Scan(&pid); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	return s.reset(ctx, pid, `id=$2`, jobID)
}

// RetryPipeline reruns every failed or canceled job.
func (s *Store) RetryPipeline(ctx context.Context, pipelineID int64) error {
	return s.reset(ctx, pipelineID, `status IN ('failed','canceled')`)
}

// PlayManualJob starts a manual job once everything it depends on has finished.
func (s *Store) PlayManualJob(ctx context.Context, jobID int64) error {
	j, err := scanJob(s.DB.QueryRow(ctx, `SELECT `+jobCols+` FROM jobs j WHERE id=$1`, jobID))
	if err != nil {
		return err
	}
	if j.Status != Manual {
		return fmt.Errorf("%w: job is not manual", ErrInvalid)
	}
	jobs, err := s.jobs(ctx, `WHERE pipeline_id=$1`, j.PipelineID)
	if err != nil {
		return err
	}
	var plan []PlannedJob
	statuses := map[string]string{}
	for _, o := range jobs {
		w := o.When
		if o.ID == j.ID {
			w = "on_success" // ask Resolve whether dependencies allow it to run
		}
		plan = append(plan, PlannedJob{Name: o.Name, StageIndex: o.StageIdx, Needs: o.Needs, When: w, AllowFailure: o.AllowFailure})
		statuses[o.Name] = o.Status
	}
	statuses[j.Name] = Created
	ready, _ := Resolve(plan, statuses)
	ok := false
	for _, n := range ready {
		ok = ok || n == j.Name
	}
	if !ok {
		return fmt.Errorf("%w: earlier jobs have not finished successfully", ErrInvalid)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE jobs SET status='pending' WHERE id=$1 AND status='manual'`, jobID); err != nil {
		return err
	}
	s.DB.Exec(ctx, `SELECT pg_notify('gitpit_jobs','')`)
	return s.Eval(ctx, j.PipelineID)
}
