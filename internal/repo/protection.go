package repo

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"

	"gitpit/internal/user"
)

// Querier is satisfied by pgx pools, conns and txs.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Protection is one protected-branch rule. Pattern is an exact branch name or a glob where * matches anything (including /).
type Protection struct {
	ID                                         int64
	Pattern                                    string
	BlockForcePush, RequireMR, RequirePipeline bool
}

// Match reports whether branch matches the rule's pattern.
func (p Protection) Match(branch string) bool { return globMatch(p.Pattern, branch) }

// globMatch: only * is special. shortcut: no ? or [..], add if users ask.
func globMatch(pat, s string) bool {
	parts := strings.Split(pat, "*")
	if len(parts) == 1 {
		return pat == s
	}
	if !strings.HasPrefix(s, parts[0]) || !strings.HasSuffix(s, parts[len(parts)-1]) || len(s) < len(parts[0])+len(parts[len(parts)-1]) {
		return false
	}
	s = s[len(parts[0]) : len(s)-len(parts[len(parts)-1])]
	for _, m := range parts[1 : len(parts)-1] {
		i := strings.Index(s, m)
		if i < 0 {
			return false
		}
		s = s[i+len(m):]
	}
	return true
}

// ListProtections returns all rules of a repo.
func ListProtections(ctx context.Context, db Querier, repoID int64) ([]Protection, error) {
	rows, err := db.Query(ctx, `SELECT id, pattern, block_force_push, require_mr, require_pipeline FROM protected_branches WHERE repo_id=$1 ORDER BY pattern`, repoID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (p Protection, err error) {
		err = r.Scan(&p.ID, &p.Pattern, &p.BlockForcePush, &p.RequireMR, &p.RequirePipeline)
		return
	})
}

// ProtectionFor merges every rule matching branch (any rule requiring something wins). ok=false: unprotected.
func ProtectionFor(ctx context.Context, db Querier, repoID int64, branch string) (p Protection, ok bool, err error) {
	all, err := ListProtections(ctx, db, repoID)
	for _, x := range all {
		if x.Match(branch) {
			ok = true
			p.BlockForcePush = p.BlockForcePush || x.BlockForcePush
			p.RequireMR = p.RequireMR || x.RequireMR
			p.RequirePipeline = p.RequirePipeline || x.RequirePipeline
		}
	}
	return p, ok, err
}

// IsProtected reports whether any rule matches branch.
func IsProtected(ctx context.Context, db Querier, repoID int64, branch string) (bool, error) {
	_, ok, err := ProtectionFor(ctx, db, repoID, branch)
	return ok, err
}

// SaveProtection upserts a rule by (repo, pattern).
func (s *Store) SaveProtection(ctx context.Context, r *Repo, p Protection) error {
	p.Pattern = strings.TrimSpace(p.Pattern)
	if p.Pattern == "" || strings.ContainsAny(p.Pattern, " \t\n") {
		return user.InvalidError("branch pattern must be a branch name or glob without spaces")
	}
	_, err := s.DB.Exec(ctx, `INSERT INTO protected_branches (repo_id, pattern, block_force_push, require_mr, require_pipeline) VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (repo_id, pattern) DO UPDATE SET block_force_push=EXCLUDED.block_force_push, require_mr=EXCLUDED.require_mr, require_pipeline=EXCLUDED.require_pipeline`,
		r.ID, p.Pattern, p.BlockForcePush, p.RequireMR, p.RequirePipeline)
	return err
}

func (s *Store) DeleteProtection(ctx context.Context, r *Repo, id int64) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM protected_branches WHERE repo_id=$1 AND id=$2`, r.ID, id)
	return err
}
