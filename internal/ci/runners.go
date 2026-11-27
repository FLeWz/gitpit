package ci

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type Runner struct {
	ID              int64
	Name            string
	Tags, Executors []string
	Version, Scope  string // scope: instance | repo
	RepoID          *int64
	CreatedAt       time.Time
	LastSeen        *time.Time
}

const runnerCols = `id, name, tags, executors, version, scope, repo_id, created_at, last_seen`

func scanRunner(row pgx.Row) (*Runner, error) {
	r := &Runner{}
	err := row.Scan(&r.ID, &r.Name, &r.Tags, &r.Executors, &r.Version, &r.Scope, &r.RepoID, &r.CreatedAt, &r.LastSeen)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrBadToken
	}
	return r, err
}

// RegToken is a registration token row (the secret itself is shown once at creation).
type RegToken struct {
	ID        int64
	RepoID    *int64 // nil = instance-wide
	CreatedAt time.Time
}

// NewRegistrationToken creates an instance-wide (repoID nil) or per-repo registration token.
// The secret is returned once; only its hash is stored. id is for DeleteRegistrationToken.
func (s *Store) NewRegistrationToken(ctx context.Context, repoID *int64) (token string, id int64, err error) {
	tok, hash := newToken("gpreg_")
	err = s.DB.QueryRow(ctx, `INSERT INTO runner_registration_tokens (token_hash, repo_id) VALUES ($1,$2) RETURNING id`, hash, repoID).Scan(&id)
	return tok, id, err
}

// ListRegistrationTokens lists instance-wide tokens (repoID nil) or one repo's tokens.
func (s *Store) ListRegistrationTokens(ctx context.Context, repoID *int64) ([]RegToken, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, repo_id, created_at FROM runner_registration_tokens
		WHERE repo_id IS NOT DISTINCT FROM $1 ORDER BY id`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RegToken
	for rows.Next() {
		var t RegToken
		if err := rows.Scan(&t.ID, &t.RepoID, &t.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DeleteRegistrationToken deletes a token of the given scope (repoID nil = instance-wide).
func (s *Store) DeleteRegistrationToken(ctx context.Context, id int64, repoID *int64) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM runner_registration_tokens WHERE id=$1 AND repo_id IS NOT DISTINCT FROM $2`, id, repoID)
	return err
}

// ListRunners lists every runner (repoID nil) or the runners dedicated to one repo.
func (s *Store) ListRunners(ctx context.Context, repoID *int64) ([]*Runner, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+runnerCols+` FROM runners WHERE $1::bigint IS NULL OR repo_id=$1 ORDER BY id`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Runner
	for rows.Next() {
		r, err := scanRunner(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteRunner removes a runner (repoID nil = any; otherwise only if dedicated to that repo).
func (s *Store) DeleteRunner(ctx context.Context, id int64, repoID *int64) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM runners WHERE id=$1 AND ($2::bigint IS NULL OR repo_id=$2)`, id, repoID)
	return err
}

// RemoveBuiltinRunners drops runners named "builtin-*" (the in-process runner re-registers at every start).
func (s *Store) RemoveBuiltinRunners(ctx context.Context) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM runners WHERE scope='instance' AND name LIKE 'builtin-%'`)
	return err
}

var validExecutors = []string{"docker", "vm"}

// Register exchanges a registration token for a new runner and returns the runner token (shown once).
func (s *Store) Register(ctx context.Context, regToken, name string, tags, executors []string, version string) (string, error) {
	var repoID *int64
	err := s.DB.QueryRow(ctx, `SELECT repo_id FROM runner_registration_tokens WHERE token_hash=$1`, hashToken(regToken)).Scan(&repoID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrBadToken
	}
	if err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 100 || len(executors) == 0 {
		return "", fmt.Errorf("%w: name and at least one executor are required", ErrInvalid)
	}
	for _, e := range executors {
		if !slices.Contains(validExecutors, e) {
			return "", fmt.Errorf("%w: unknown executor %q", ErrInvalid, e)
		}
	}
	if tags == nil {
		tags = []string{}
	}
	scope := "instance"
	if repoID != nil {
		scope = "repo"
	}
	tok, hash := newToken("gpr_")
	_, err = s.DB.Exec(ctx, `INSERT INTO runners (name, token_hash, tags, executors, version, scope, repo_id, last_seen)
		VALUES ($1,$2,$3,$4,$5,$6,$7, now())`, name, hash, tags, executors, version, scope, repoID)
	return tok, err
}

// AuthRunner resolves a runner token and records last_seen. ErrBadToken if unknown.
func (s *Store) AuthRunner(ctx context.Context, token string) (*Runner, error) {
	return scanRunner(s.DB.QueryRow(ctx, `UPDATE runners SET last_seen=now() WHERE token_hash=$1 RETURNING `+runnerCols, hashToken(token)))
}
