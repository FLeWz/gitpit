package ci

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

const PageSize = 30

const pipeCols = `p.id, p.repo_id, p.ref, p.sha, p.source, p.status, p.error, p.created_by, COALESCE(u.username,''),
	p.untrusted, p.protected_ref, p.created_at, p.started_at, p.finished_at`

func scanPipeline(row pgx.Row) (*Pipeline, error) {
	p := &Pipeline{}
	err := row.Scan(&p.ID, &p.RepoID, &p.Ref, &p.SHA, &p.Source, &p.Status, &p.Error, &p.CreatedBy, &p.CreatorName,
		&p.Untrusted, &p.ProtectedRef, &p.CreatedAt, &p.StartedAt, &p.FinishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return p, err
}

// ListPipelines returns one page (1-based, PageSize rows, newest first) and the total count. Jobs are not loaded.
func (s *Store) ListPipelines(ctx context.Context, repoID int64, page int) ([]*Pipeline, int, error) {
	page = max(page, 1)
	var total int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM pipelines WHERE repo_id=$1`, repoID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.DB.Query(ctx, `SELECT `+pipeCols+` FROM pipelines p LEFT JOIN users u ON u.id=p.created_by
		WHERE p.repo_id=$1 ORDER BY p.id DESC LIMIT $2 OFFSET $3`, repoID, PageSize, (page-1)*PageSize)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []*Pipeline
	for rows.Next() {
		p, err := scanPipeline(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, p)
	}
	return out, total, rows.Err()
}

// GetPipeline loads a pipeline of repoID with its jobs (stage, then id order): two queries.
func (s *Store) GetPipeline(ctx context.Context, repoID, id int64) (*Pipeline, error) {
	p, err := scanPipeline(s.DB.QueryRow(ctx, `SELECT `+pipeCols+` FROM pipelines p LEFT JOIN users u ON u.id=p.created_by
		WHERE p.id=$1 AND p.repo_id=$2`, id, repoID))
	if err != nil {
		return nil, err
	}
	p.Jobs, err = s.jobs(ctx, `WHERE j.pipeline_id=$1 ORDER BY j.stage_idx, j.id`, id)
	return p, err
}

// GetJob loads a job that belongs to repoID.
func (s *Store) GetJob(ctx context.Context, repoID, id int64) (*JobRun, error) {
	return scanJob(s.DB.QueryRow(ctx, `SELECT `+jobCols+` FROM jobs j WHERE j.id=$1 AND j.repo_id=$2`, id, repoID))
}

// GetJobByID loads a job without a repo check (runner API only).
func (s *Store) GetJobByID(ctx context.Context, id int64) (*JobRun, error) {
	return scanJob(s.DB.QueryRow(ctx, `SELECT `+jobCols+` FROM jobs j WHERE j.id=$1`, id))
}

// LatestStatus is the status of the newest pipeline for a branch/tag short name ("" = any ref) for badges.
// Returns "" when there is none.
func (s *Store) LatestStatus(ctx context.Context, repoID int64, ref string) (string, error) {
	var st string
	err := s.DB.QueryRow(ctx, `SELECT status FROM pipelines WHERE repo_id=$1
		AND ($2='' OR ref='refs/heads/'||$2 OR ref='refs/tags/'||$2) ORDER BY id DESC LIMIT 1`, repoID, ref).Scan(&st)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return st, err
}
