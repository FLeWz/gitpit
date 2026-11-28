package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"gitpit/internal/git"
	"gitpit/internal/user"
)

// Store owns repo rows (DB) and bare repos (Root/repos/<owner>/<name>.git).
type Store struct {
	DB   *pgxpool.Pool
	Root string // GITPIT_DATA_DIR

	ImportAllowPrivate bool // GITPIT_IMPORT_ALLOW_PRIVATE: imports may reach internal hosts/ports
}

var ErrExists = user.InvalidError("a repository with that name already exists")

// Dir is the bare repo path. Owner/Name are validated names, never raw input.
func (s *Store) Dir(r *Repo) string { return filepath.Join(s.Root, "repos", r.Owner, r.Name+".git") }

// Git is a git.Repo handle for r.
func (s *Store) Git(r *Repo) git.Repo { return git.Repo{Dir: s.Dir(r)} }

const cols = `r.id, r.owner_id, o.username, r.name, r.description, r.website, r.topics, r.visibility, r.default_branch, r.archived,
	r.merge_requests_enabled, r.issues_enabled, r.anonymous_merge_requests, r.anon_mr_moderation, r.mr_merge_strategy,
	r.created_at, r.updated_at, r.pushed_at, r.import_status, r.import_error, COALESCE(c.level, ''),
	COALESCE((SELECT value='true' FROM settings WHERE key='allow_anonymous_read'), false)`

// from joins the owner and the viewer's collaborator row; $1 is the viewer id (0 = anonymous).
const from = ` FROM repos r JOIN users o ON o.id=r.owner_id
	LEFT JOIN repo_collaborators c ON c.repo_id=r.id AND c.user_id=$1`

func scan(row pgx.Row, viewer int64) (*Repo, error) {
	r := &Repo{CollabUserID: viewer}
	err := row.Scan(&r.ID, &r.OwnerID, &r.Owner, &r.Name, &r.Description, &r.Website, &r.Topics, &r.Visibility, &r.DefaultBranch, &r.Archived,
		&r.MergeRequestsEnabled, &r.IssuesEnabled, &r.AnonymousMergeRequests, &r.AnonModeration, &r.MRMergeStrategy,
		&r.CreatedAt, &r.UpdatedAt, &r.PushedAt, &r.ImportStatus, &r.ImportError, &r.CollabLevel, &r.AnonRead)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

func viewerID(u *user.User) int64 {
	if u == nil {
		return 0
	}
	return u.ID
}

// Get loads owner/name (case-insensitive) with permission context for viewer (nil = anonymous).
// It does NOT check access: callers must use Can.
func (s *Store) Get(ctx context.Context, viewer *user.User, owner, name string) (*Repo, error) {
	return scan(s.DB.QueryRow(ctx, `SELECT `+cols+from+`
		WHERE lower(o.username)=lower($2) AND lower(r.name)=lower($3)`, viewerID(viewer), owner, name), viewerID(viewer))
}

// GetByID is Get for a repo id (the hooks only know GITPIT_REPO_ID). Does NOT check access.
func (s *Store) GetByID(ctx context.Context, viewer *user.User, id int64) (*Repo, error) {
	return scan(s.DB.QueryRow(ctx, `SELECT `+cols+from+` WHERE r.id=$2`, viewerID(viewer), id), viewerID(viewer))
}

// LoadHeader fills the repo-tab fields (open issue/MR counts, published releases) in one query.
func (s *Store) LoadHeader(ctx context.Context, rp *Repo) error {
	return s.DB.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM issues WHERE repo_id=$1 AND state='open'),
		(SELECT count(*) FROM merge_requests WHERE repo_id=$1 AND state='open'),
		(SELECT count(*) FROM releases WHERE repo_id=$1 AND NOT draft)`, rp.ID).Scan(&rp.OpenIssues, &rp.OpenMRs, &rp.Releases)
}

type ListOpts struct {
	Search     string
	Sort       string // "updated" (default) | "name"
	Visibility string // "" | "public" | "private"
}

// ListForUser returns owner's repos that viewer may read, in one query.
// shortcut: capped at 500 rows, add paging when someone has more.
func (s *Store) ListForUser(ctx context.Context, viewer *user.User, ownerID int64, o ListOpts) ([]*Repo, error) {
	order := "r.updated_at DESC, r.id"
	if o.Sort == "name" {
		order = "lower(r.name)"
	}
	v := viewerID(viewer)
	seeAll := viewer != nil && (viewer.ID == ownerID || viewer.IsAdmin())
	rows, err := s.DB.Query(ctx, `SELECT `+cols+from+`
		WHERE r.owner_id=$2
		  AND ($3='' OR strpos(lower(r.name), lower($3))>0 OR strpos(lower(r.description), lower($3))>0)
		  AND ($4='' OR r.visibility=$4)
		  AND (r.visibility='public' OR $5 OR c.user_id IS NOT NULL)
		ORDER BY `+order+` LIMIT 500`, v, ownerID, o.Search, o.Visibility, seeAll)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Repo
	for rows.Next() {
		r, err := scan(rows, v)
		if err != nil {
			return nil, err
		}
		if Can(viewer, r, Read) { // SQL is a prefilter; Can decides (e.g. anonymous)
			out = append(out, r)
		}
	}
	return out, rows.Err()
}

// ListVisible returns up to limit repos of ALL owners that viewer may read (most recently pushed first), in one query.
// It fetches limit+1 rows so the caller can tell whether more exist.
func (s *Store) ListVisible(ctx context.Context, viewer *user.User, limit int) ([]*Repo, error) {
	v := viewerID(viewer)
	rows, err := s.DB.Query(ctx, `SELECT `+cols+from+`
		WHERE r.visibility='public' OR $2 OR r.owner_id=$1 OR c.user_id IS NOT NULL
		ORDER BY COALESCE(r.pushed_at, r.updated_at) DESC, r.id LIMIT $3`, v, viewer != nil && viewer.IsAdmin(), limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Repo
	for rows.Next() {
		r, err := scan(rows, v)
		if err != nil {
			return nil, err
		}
		if Can(viewer, r, Read) { // SQL is a prefilter; Can decides (e.g. anonymous, disabled users)
			out = append(out, r)
		}
	}
	return out, rows.Err()
}

type CreateOpts struct {
	Description   string
	Visibility    string // default private
	DefaultBranch string // default main
	Readme        bool
	Gitignore     bool
}

func validVisibility(v string) error {
	if v != "public" && v != "private" {
		return user.InvalidError("visibility must be public or private")
	}
	return nil
}

func checkDescription(d string) error {
	if len(d) > 500 {
		return user.InvalidError("description is too long (max 500 bytes)")
	}
	return nil
}

func isUnique(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

// Create inserts the row, then initialises the bare repo (config + hooks, optional
// first commit). On any failure both are rolled back.
func (s *Store) Create(ctx context.Context, owner *user.User, name string, o CreateOpts) (*Repo, error) {
	if err := ValidName(name); err != nil {
		return nil, err
	}
	if o.Visibility == "" {
		o.Visibility = "private"
	}
	if o.DefaultBranch == "" {
		o.DefaultBranch = "master"
	}
	if err := validVisibility(o.Visibility); err != nil {
		return nil, err
	}
	if err := checkDescription(o.Description); err != nil {
		return nil, err
	}
	if git.ValidRef(o.DefaultBranch) != nil || strings.HasPrefix(o.DefaultBranch, "refs/") {
		return nil, user.InvalidError("invalid default branch name")
	}
	var id int64
	err := s.DB.QueryRow(ctx, `INSERT INTO repos (owner_id, name, description, visibility, default_branch)
		VALUES ($1,$2,$3,$4,$5) RETURNING id`, owner.ID, name, o.Description, o.Visibility, o.DefaultBranch).Scan(&id)
	if isUnique(err) {
		return nil, ErrExists
	}
	if err != nil {
		return nil, fmt.Errorf("create repo %s/%s: %w", owner.Username, name, err)
	}
	r, err := s.Get(ctx, owner, owner.Username, name)
	if err == nil {
		err = s.initDisk(ctx, r, owner, o)
	}
	if err != nil {
		s.DB.Exec(context.WithoutCancel(ctx), `DELETE FROM repos WHERE id=$1`, id)
		os.RemoveAll(s.Dir(&Repo{Owner: owner.Username, Name: name}))
		return nil, fmt.Errorf("init repo %s/%s: %w", owner.Username, name, err)
	}
	return r, nil
}

// hookScript execs `gitpit hook <name>`. A missing binary (tests, dev) is a no-op, except for
// proc-receive, which must not silently accept a refs/for push it cannot turn into a merge request.
const hookScript = `#!/bin/sh
bin="${GITPIT_BIN:-gitpit}"
command -v "$bin" >/dev/null 2>&1 || { %s; }
exec "$bin" hook %s
`

var hookNames = []string{"pre-receive", "post-receive", "proc-receive"}

func (s *Store) initDisk(ctx context.Context, r *Repo, owner *user.User, o CreateOpts) error {
	dir := s.Dir(r)
	os.RemoveAll(dir) // stale dir of a deleted owner/repo must not leak into the new one
	if err := s.Git(r).Init(ctx, true, r.DefaultBranch); err != nil {
		return err
	}
	if err := installHooks(ctx, dir); err != nil {
		return err
	}
	files := map[string]string{}
	if o.Readme {
		files["README.md"] = "# " + r.Name + "\n"
		if o.Description != "" {
			files["README.md"] += "\n" + o.Description + "\n"
		}
	}
	if o.Gitignore {
		files[".gitignore"] = "# OS / editor\n.DS_Store\nThumbs.db\n*.swp\n.idea/\n.vscode/\n\n# build\n*.log\n*.tmp\n"
	}
	if len(files) == 0 {
		return nil
	}
	return s.initialCommit(ctx, dir, r.DefaultBranch, owner, files)
}

// installHooks sets the receive config and writes the hook scripts (shared by create and import).
func installHooks(ctx context.Context, dir string) error {
	if err := writeHooks(ctx, dir); err != nil {
		return err
	}
	return nil
}

// writeHooks (re)writes the hook scripts and the receive config of the bare repo at dir; idempotent.
func writeHooks(ctx context.Context, dir string) error {
	for _, kv := range [][2]string{{"receive.procReceiveRefs", "refs/for"}, {"receive.advertisePushOptions", "true"}} {
		if _, err := gitRun(ctx, dir, nil, nil, "config", kv[0], kv[1]); err != nil {
			return err
		}
	}
	for _, h := range hookNames {
		missing := "exit 0"
		if h == "proc-receive" {
			missing = `echo "gitpit: hook binary not found" >&2; exit 1`
		}
		if err := os.WriteFile(filepath.Join(dir, "hooks", h), fmt.Appendf(nil, hookScript, missing, h), 0o755); err != nil {
			return err
		}
	}
	return nil
}

// EnsureHooks refreshes hooks and receive config of every repo (run at startup: repos created by
// older versions get the new scripts). Repos whose directory is missing are skipped.
func (s *Store) EnsureHooks(ctx context.Context) error {
	rows, err := s.DB.Query(ctx, `SELECT o.username, r.name FROM repos r JOIN users o ON o.id=r.owner_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var errs []error
	for rows.Next() {
		var r Repo
		if err := rows.Scan(&r.Owner, &r.Name); err != nil {
			return err
		}
		dir := s.Dir(&r)
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		if err := writeHooks(ctx, dir); err != nil {
			errs = append(errs, fmt.Errorf("%s/%s: %w", r.Owner, r.Name, err))
		}
	}
	return errors.Join(append(errs, rows.Err())...)
}

// initialCommit writes files as a root commit with plumbing (no worktree needed).
func (s *Store) initialCommit(ctx context.Context, dir, branch string, who *user.User, files map[string]string) error {
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	slices.Sort(names) // mktree wants sorted input
	var tree bytes.Buffer
	for _, n := range names {
		sha, err := gitRun(ctx, dir, strings.NewReader(files[n]), nil, "hash-object", "-w", "--stdin")
		if err != nil {
			return err
		}
		fmt.Fprintf(&tree, "100644 blob %s\t%s\n", sha, n)
	}
	treeSHA, err := gitRun(ctx, dir, &tree, nil, "mktree")
	if err != nil {
		return err
	}
	email := who.Email
	if email == "" {
		email = who.Username + "@users.noreply.gitpit"
	}
	env := []string{"GIT_AUTHOR_NAME=" + who.Username, "GIT_AUTHOR_EMAIL=" + email,
		"GIT_COMMITTER_NAME=" + who.Username, "GIT_COMMITTER_EMAIL=" + email}
	commit, err := gitRun(ctx, dir, nil, env, "commit-tree", treeSHA, "-m", "Initial commit")
	if err != nil {
		return err
	}
	_, err = gitRun(ctx, dir, nil, nil, "update-ref", "refs/heads/"+branch, commit)
	return err
}

// gitRun runs git against a bare repo dir with an arg slice (never a shell) and returns trimmed stdout.
func gitRun(ctx context.Context, dir string, stdin io.Reader, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--git-dir", dir}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = stdin
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// Delete removes the row (cascading collaborators) and then the bare repo.
func (s *Store) Delete(ctx context.Context, r *Repo) error {
	if _, err := s.DB.Exec(ctx, `DELETE FROM repos WHERE id=$1`, r.ID); err != nil {
		return fmt.Errorf("delete repo %d: %w", r.ID, err)
	}
	if err := os.RemoveAll(s.Dir(r)); err != nil {
		return fmt.Errorf("remove repo dir: %w", err)
	}
	if err := os.RemoveAll(filepath.Join(s.Root, "releases", strconv.FormatInt(r.ID, 10))); err != nil { // release assets
		return fmt.Errorf("remove release files: %w", err)
	}
	return nil
}

// move runs fn(tx) and renames the repo dir from old to neu inside it; if the commit fails the dir goes back.
func (s *Store) move(ctx context.Context, old, neu string, fn func(pgx.Tx) error) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := fn(tx); err != nil {
		if isUnique(err) {
			return ErrExists
		}
		return err
	}
	if _, err := os.Stat(neu); err == nil {
		return ErrExists
	}
	if err := os.MkdirAll(filepath.Dir(neu), 0o755); err != nil {
		return err
	}
	if err := os.Rename(old, neu); err != nil {
		return fmt.Errorf("move repo dir: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		if rerr := os.Rename(neu, old); rerr != nil {
			slog.Error("repo move rollback failed", "from", neu, "to", old, "err", rerr)
		}
		return err
	}
	return nil
}

func (s *Store) Rename(ctx context.Context, r *Repo, name string) error {
	if err := ValidName(name); err != nil {
		return err
	}
	neu := *r
	neu.Name = name
	err := s.move(ctx, s.Dir(r), s.Dir(&neu), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE repos SET name=$2, updated_at=now() WHERE id=$1`, r.ID, name)
		return err
	})
	if err == nil {
		r.Name = name
	}
	return err
}

// Transfer hands the repo to another user; the new owner's collaborator row (if any) is dropped.
func (s *Store) Transfer(ctx context.Context, r *Repo, to *user.User) error {
	if to.ID == r.OwnerID {
		return user.InvalidError("that user already owns this repository")
	}
	neu := *r
	neu.Owner = to.Username
	err := s.move(ctx, s.Dir(r), s.Dir(&neu), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM repo_collaborators WHERE repo_id=$1 AND user_id=$2`, r.ID, to.ID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE repos SET owner_id=$2, updated_at=now() WHERE id=$1`, r.ID, to.ID)
		return err
	})
	if err == nil {
		r.OwnerID, r.Owner = to.ID, to.Username
	}
	return err
}

func (s *Store) SetArchived(ctx context.Context, r *Repo, archived bool) error {
	if _, err := s.DB.Exec(ctx, `UPDATE repos SET archived=$2, updated_at=now() WHERE id=$1`, r.ID, archived); err != nil {
		return err
	}
	r.Archived = archived
	return nil
}

type Settings struct {
	Description          string
	Website              string
	Topics               []string
	Visibility           string
	DefaultBranch        string
	MergeRequestsEnabled bool
	IssuesEnabled        bool
	MRMergeStrategy      string
}

// UpdateSettings validates and saves general settings; a changed default branch must exist
// once the repo has any branch, and HEAD is repointed.
func (s *Store) UpdateSettings(ctx context.Context, r *Repo, st Settings) error {
	if err := validVisibility(st.Visibility); err != nil {
		return err
	}
	if err := checkDescription(st.Description); err != nil {
		return err
	}
	if err := ValidWebsite(st.Website); err != nil {
		return err
	}
	if st.Topics == nil {
		st.Topics = []string{}
	}
	if len(st.Topics) > MaxTopics || slices.ContainsFunc(st.Topics, func(t string) bool { return !TopicRe.MatchString(t) }) {
		return user.InvalidError("invalid topics")
	}
	if !slices.Contains([]string{"merge", "squash", "rebase"}, st.MRMergeStrategy) {
		return user.InvalidError("merge strategy must be merge, squash or rebase")
	}
	if git.ValidRef(st.DefaultBranch) != nil || strings.HasPrefix(st.DefaultBranch, "refs/") {
		return user.InvalidError("invalid default branch name")
	}
	if st.DefaultBranch != r.DefaultBranch {
		refs, err := s.Git(r).Refs(ctx)
		if err != nil {
			return err
		}
		hasBranches, found := false, false
		for _, ref := range refs {
			if ref.Kind == "branch" {
				hasBranches = true
				found = found || ref.Name == st.DefaultBranch
			}
		}
		if hasBranches && !found {
			return user.InvalidError("branch " + st.DefaultBranch + " does not exist")
		}
		if _, err := gitRun(ctx, s.Dir(r), nil, nil, "symbolic-ref", "HEAD", "refs/heads/"+st.DefaultBranch); err != nil {
			return err
		}
	}
	_, err := s.DB.Exec(ctx, `UPDATE repos SET description=$2, visibility=$3, default_branch=$4, merge_requests_enabled=$5,
		issues_enabled=$6, mr_merge_strategy=$7, website=$8, topics=$9, updated_at=now() WHERE id=$1`,
		r.ID, st.Description, st.Visibility, st.DefaultBranch, st.MergeRequestsEnabled, st.IssuesEnabled, st.MRMergeStrategy, st.Website, st.Topics)
	if err != nil {
		return err
	}
	r.Description, r.Visibility, r.DefaultBranch = st.Description, st.Visibility, st.DefaultBranch
	r.Website, r.Topics = st.Website, st.Topics
	r.MergeRequestsEnabled, r.IssuesEnabled, r.MRMergeStrategy = st.MergeRequestsEnabled, st.IssuesEnabled, st.MRMergeStrategy
	return nil
}

// MarkPushed records a push (called by the post-receive hook). db may be a pgx.Conn.
func MarkPushed(ctx context.Context, db user.DBTX, repoID int64) error {
	_, err := db.Exec(ctx, `UPDATE repos SET pushed_at=now(), updated_at=now() WHERE id=$1`, repoID)
	return err
}

type Collaborator struct {
	UserID   int64
	Username string
	Level    string
}

func (s *Store) Collaborators(ctx context.Context, r *Repo) ([]Collaborator, error) {
	rows, err := s.DB.Query(ctx, `SELECT u.id, u.username, c.level FROM repo_collaborators c
		JOIN users u ON u.id=c.user_id WHERE c.repo_id=$1 ORDER BY lower(u.username)`, r.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Collaborator
	for rows.Next() {
		var c Collaborator
		if err := rows.Scan(&c.UserID, &c.Username, &c.Level); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SetCollaborator adds username at level, or changes their level.
func (s *Store) SetCollaborator(ctx context.Context, r *Repo, username, level string) error {
	if levelRank[level] == 0 {
		return user.InvalidError("level must be read, write or admin")
	}
	u, err := user.ByUsername(ctx, s.DB, strings.TrimSpace(username))
	if errors.Is(err, user.ErrNotFound) {
		return user.InvalidError("no such user")
	}
	if err != nil {
		return err
	}
	if u.ID == r.OwnerID {
		return user.InvalidError("the owner already has full access")
	}
	_, err = s.DB.Exec(ctx, `INSERT INTO repo_collaborators (repo_id, user_id, level) VALUES ($1,$2,$3)
		ON CONFLICT (repo_id, user_id) DO UPDATE SET level=EXCLUDED.level`, r.ID, u.ID, level)
	return err
}

func (s *Store) RemoveCollaborator(ctx context.Context, r *Repo, userID int64) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM repo_collaborators WHERE repo_id=$1 AND user_id=$2`, r.ID, userID)
	return err
}
