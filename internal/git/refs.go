package git

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
)

// UpdateRef points ref at sha. A non-empty old makes it a compare-and-swap (use the zero sha to require
// that the ref does not exist yet); a lost race returns an error.
func (r Repo) UpdateRef(ctx context.Context, ref, sha, old string) error {
	args := []string{"update-ref", "--end-of-options", ref, sha}
	if old != "" {
		args = append(args, old)
	}
	return r.updateRef(ctx, ref, args)
}

// DeleteRef deletes ref; a non-empty old must match its current value.
func (r Repo) DeleteRef(ctx context.Context, ref, old string) error {
	args := []string{"update-ref", "-d", "--end-of-options", ref}
	if old != "" {
		args = append(args, old)
	}
	return r.updateRef(ctx, ref, args)
}

func (r Repo) updateRef(ctx context.Context, ref string, args []string) error {
	if err := ValidRef(ref); err != nil {
		return err
	}
	_, err := r.run(ctx, args...)
	return err
}

// CommitsBetween lists up to limit commits reachable from head but not from base (newest first).
func (r Repo) CommitsBetween(ctx context.Context, base, head string, limit int) ([]Commit, error) {
	if err := errors.Join(ValidRef(base), ValidRef(head)); err != nil {
		return nil, err
	}
	b, err := r.run(ctx, "log", "-z", commitFmt, "-n", strconv.Itoa(max(limit, 1)), "--end-of-options", fmt.Sprintf("%s..%s", base, head))
	if err != nil {
		return nil, err
	}
	return parseCommits(b), nil
}

// Archive streams `git archive` of the commit sha (format "zip" or "tar.gz") with every entry under prefix
// (e.g. "repo-v1/"). sha must be a resolved object id (ResolveRef), so it cannot be read as an option.
func (r Repo) Archive(ctx context.Context, format, prefix, sha string) (io.ReadCloser, error) {
	if format != "zip" && format != "tar.gz" {
		return nil, fmt.Errorf("%w: archive format %q", ErrInvalid, format)
	}
	if hasCtl(prefix) || !shaRe.MatchString(sha) {
		return nil, fmt.Errorf("%w: archive %q %q", ErrInvalid, prefix, sha)
	}
	return r.start(ctx, nil, "archive", "--format="+format, "--prefix="+prefix, sha)
}

var shaRe = regexp.MustCompile(`^[0-9a-f]{40,64}$`)
