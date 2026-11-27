package repo

import (
	"context"

	"gitpit/internal/settings"
	"gitpit/internal/user"
)

// SetAnonymous saves the per-repo anonymous-MR switch and moderation flag (DESIGN §8.2).
// Enabling needs the instance switch, a public repo and MRs on; disabling is always allowed.
func (s *Store) SetAnonymous(ctx context.Context, r *Repo, enabled, moderation bool) error {
	if enabled {
		set, err := settings.Get(ctx, s.DB)
		switch {
		case err != nil:
			return err
		case !set.AllowAnonymousMRs:
			return user.InvalidError("anonymous merge requests are not enabled for this instance (ask an admin)")
		case !r.Public():
			return user.InvalidError("anonymous merge requests need a public repository")
		case !r.MergeRequestsEnabled:
			return user.InvalidError("turn merge requests on first")
		}
	}
	if _, err := s.DB.Exec(ctx, `UPDATE repos SET anonymous_merge_requests=$2, anon_mr_moderation=$3, updated_at=now() WHERE id=$1`, r.ID, enabled, moderation); err != nil {
		return err
	}
	r.AnonymousMergeRequests, r.AnonModeration = enabled, moderation
	return nil
}
