package ci

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"gitpit/internal/runner"
)

const maxArtifactBytes = 1 << 30 // shortcut: fixed 1 GiB per job, make it a setting when someone needs more

func (s *Store) LogPath(jobID int64) string {
	return filepath.Join(s.Root, "ci", "logs", strconv.FormatInt(jobID, 10)+".log")
}

func (s *Store) artifactDir(jobID int64) string {
	return filepath.Join(s.Root, "ci", "artifacts", strconv.FormatInt(jobID, 10))
}

// ArtifactFile returns the artifact zip of a job if it has one (for the UI download link).
func (s *Store) ArtifactFile(jobID int64) (string, bool) {
	p := filepath.Join(s.artifactDir(jobID), "artifacts.zip")
	_, err := os.Stat(p)
	return p, err == nil
}

// LogReader reads a job log at byte offsets; the SSE endpoint polls it while the job runs.
type LogReader struct{ Path string }

func (s *Store) LogReader(jobID int64) LogReader { return LogReader{s.LogPath(jobID)} }

// ReadFrom returns up to max bytes starting at offset (empty when there is nothing new or no log yet).
func (l LogReader) ReadFrom(offset int64, max int) ([]byte, error) {
	f, err := os.Open(l.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, max)
	n, err := f.ReadAt(buf, offset)
	if err == io.EOF {
		err = nil
	}
	return buf[:n], err
}

// ErrRange: the chunk does not start where the stored trace ends. Have = bytes received so far.
type ErrRange struct{ Have int64 }

func (e *ErrRange) Error() string { return fmt.Sprintf("trace offset mismatch, have %d bytes", e.Have) }

// AppendTrace appends a chunk from the owning runner. start must equal the bytes received so far;
// an already-stored range is accepted again (idempotent retry). Secrets are masked before writing.
func (s *Store) AppendTrace(ctx context.Context, runnerID, jobID, start int64, chunk []byte) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var have int64
	var owner *int64
	var status string
	err = tx.QueryRow(ctx, `SELECT trace_bytes, runner_id, status FROM jobs WHERE id=$1 FOR UPDATE`, jobID).Scan(&have, &owner, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if owner == nil || *owner != runnerID || status != Running {
		return ErrConflict
	}
	end := start + int64(len(chunk))
	if start != have {
		if start < have && end <= have {
			return nil
		}
		return &ErrRange{Have: have}
	}
	if err := os.MkdirAll(filepath.Dir(s.LogPath(jobID)), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(s.LogPath(jobID), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	// Defence in depth: the runner masks too. Per-chunk only, a secret split across chunks relies on the runner.
	var out bytes.Buffer
	mw := runner.NewMaskWriter(&out, s.traceSecrets(ctx, jobID))
	mw.Write(chunk)
	mw.Flush()
	_, werr := f.Write(out.Bytes())
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return werr
	}
	if _, err := tx.Exec(ctx, `UPDATE jobs SET trace_bytes=$2 WHERE id=$1`, jobID, end); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SaveArtifacts stores the uploaded zip of a running job owned by runnerID.
func (s *Store) SaveArtifacts(ctx context.Context, runnerID, jobID int64, r io.Reader) error {
	if err := s.owned(ctx, runnerID, jobID); err != nil {
		return err
	}
	dir := s.artifactDir(jobID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "upload-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, io.LimitReader(r, maxArtifactBytes+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > maxArtifactBytes {
		return fmt.Errorf("%w: artifacts larger than %d bytes", ErrInvalid, int64(maxArtifactBytes))
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, "artifacts.zip")); err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx, `UPDATE jobs SET has_artifacts=true WHERE id=$1`, jobID)
	return err
}

func (s *Store) owned(ctx context.Context, runnerID, jobID int64) error {
	var owner *int64
	var status string
	err := s.DB.QueryRow(ctx, `SELECT runner_id, status FROM jobs WHERE id=$1`, jobID).Scan(&owner, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if owner == nil || *owner != runnerID || status != Running {
		return ErrConflict
	}
	return nil
}

// Dependencies lists the jobs (with artifacts) whose artifacts job j receives: its needs, or all
// jobs of earlier stages when it has no needs.
func (s *Store) Dependencies(ctx context.Context, j *JobRun) ([]int64, error) {
	var rows pgx.Rows
	var err error
	if j.Needs != nil {
		rows, err = s.DB.Query(ctx, `SELECT id FROM jobs WHERE pipeline_id=$1 AND name = ANY($2) AND has_artifacts ORDER BY id`, j.PipelineID, j.Needs)
	} else {
		rows, err = s.DB.Query(ctx, `SELECT id FROM jobs WHERE pipeline_id=$1 AND stage_idx < $2 AND has_artifacts ORDER BY id`, j.PipelineID, j.StageIdx)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// DependencyArtifact returns the zip path of dep for running job jobID of runnerID (ErrNotFound if none/not a dependency).
func (s *Store) DependencyArtifact(ctx context.Context, runnerID, jobID, dep int64) (string, error) {
	if err := s.owned(ctx, runnerID, jobID); err != nil {
		return "", err
	}
	j, err := s.GetJobByID(ctx, jobID)
	if err != nil {
		return "", err
	}
	ids, err := s.Dependencies(ctx, j)
	if err != nil {
		return "", err
	}
	for _, id := range ids {
		if id == dep {
			if p, ok := s.ArtifactFile(dep); ok {
				return p, nil
			}
		}
	}
	return "", ErrNotFound
}

// Cleanup deletes logs and artifacts older than the retention setting (ci_retention_days, default 90).
func (s *Store) Cleanup(ctx context.Context) {
	days := 90
	var v string
	if s.DB.QueryRow(ctx, `SELECT value FROM settings WHERE key='ci_retention_days'`).Scan(&v) == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			days = n
		}
	}
	s.CleanupOlderThan(ctx, time.Now().AddDate(0, 0, -days))
}

// CleanupOlderThan removes log files and artifact dirs last modified before cutoff.
func (s *Store) CleanupOlderThan(ctx context.Context, cutoff time.Time) {
	logs, _ := os.ReadDir(filepath.Join(s.Root, "ci", "logs"))
	for _, e := range logs {
		if i, err := e.Info(); err == nil && i.ModTime().Before(cutoff) {
			os.Remove(filepath.Join(s.Root, "ci", "logs", e.Name()))
		}
	}
	arts, _ := os.ReadDir(filepath.Join(s.Root, "ci", "artifacts"))
	var gone []int64
	for _, e := range arts {
		id, perr := strconv.ParseInt(e.Name(), 10, 64)
		if i, err := e.Info(); perr == nil && err == nil && i.ModTime().Before(cutoff) {
			if os.RemoveAll(filepath.Join(s.Root, "ci", "artifacts", e.Name())) == nil {
				gone = append(gone, id)
			}
		}
	}
	if len(gone) > 0 {
		if _, err := s.DB.Exec(ctx, `UPDATE jobs SET has_artifacts=false WHERE id = ANY($1)`, gone); err != nil {
			slog.Error("ci cleanup", "err", err)
		}
	}
}
