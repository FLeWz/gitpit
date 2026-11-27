// Package mr holds merge requests: creation (web and the refs/for push flow), comments, approvals,
// close/reopen and merging. Mutating functions that take a user enforce permissions themselves
// (ErrForbidden / ErrNotFound); Open / UpdateHead / SyncBranch are for trusted callers (the proc-receive
// hook, M10b anonymous MRs) that have authorized the action already.
package mr

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"gitpit/internal/git"
	"gitpit/internal/issue"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

var (
	ErrNotFound  = errors.New("not found")
	ErrForbidden = errors.New("forbidden")
)

// CounterKind is the repo_counters.kind for MR numbers.
const CounterKind = "mr"

// Store needs a pool and a way to reach a repo's git dir (the server: repo.Store.Git; the hook: its cwd).
type Store struct {
	DB  *pgxpool.Pool
	Git func(*repo.Repo) git.Repo
}

type MR struct {
	ID, RepoID, IID                                       int64
	AuthorID                                              *int64
	Author                                                string // username, or the anonymous name
	AnonEmail                                             string // only ever show to repo admins
	Title, Description, SourceBranch, TargetBranch, Topic string
	HeadSHA, BaseSHA, State, Source, MergedBy, MergeSHA   string
	MergedAt                                              *time.Time
	CreatedAt, UpdatedAt                                  time.Time
	Comments, Approvals                                   int
}

func (m *MR) Anonymous() bool { return m.AuthorID == nil }

// HeadRef is where the head commit is kept so it survives branch deletion and is fetchable.
func HeadRef(iid int64) string { return "refs/merge-requests/" + strconv.FormatInt(iid, 10) + "/head" }

const maxTitle, maxBody = 256, 65536

func clean(title, body string) (string, string, error) {
	title = strings.TrimSpace(title)
	switch {
	case title == "":
		return "", "", user.InvalidError("title is required")
	case utf8.RuneCountInString(title) > maxTitle:
		return "", "", user.InvalidError("title is too long")
	case len(body) > maxBody:
		return "", "", user.InvalidError("text is too long")
	}
	return title, body, nil
}

// canUse: logged in, can read, MRs on, repo not archived.
func canUse(u *user.User, rp *repo.Repo) bool {
	return u != nil && rp.MergeRequestsEnabled && !rp.Archived && repo.Can(u, rp, repo.Read)
}

// NewMR describes an MR to open. AuthorID 0 = anonymous (Source must be "anonymous").
type NewMR struct {
	Source                             string // web | push | anonymous
	AuthorID                           int64
	AnonName, AnonEmail, EditTokenHash string
	Title, Description                 string
	SourceBranch, TargetBranch, Topic  string
	HeadSHA                            string
	State                              string // "" = open; anonymous MRs may start as pending_review
}

// Create opens a web MR from a source branch to a target branch of the same repo.
func (s *Store) Create(ctx context.Context, u *user.User, rp *repo.Repo, source, target, title, desc string) (*MR, error) {
	if !canUse(u, rp) {
		return nil, ErrForbidden
	}
	title, desc, err := clean(title, desc)
	if err != nil {
		return nil, err
	}
	g := s.Git(rp)
	head, err := g.ResolveRef(ctx, "refs/heads/"+source)
	if err != nil {
		return nil, user.InvalidError("source branch does not exist")
	}
	if source == target {
		return nil, user.InvalidError("source and target branch must differ")
	}
	var dup int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM merge_requests WHERE repo_id=$1 AND state='open' AND source_branch=$2 AND target_branch=$3`,
		rp.ID, source, target).Scan(&dup); err != nil {
		return nil, err
	}
	if dup > 0 {
		return nil, user.InvalidError("an open merge request for these branches already exists")
	}
	return s.Open(ctx, rp, NewMR{Source: "web", AuthorID: u.ID, Title: title, Description: desc,
		SourceBranch: source, TargetBranch: target, HeadSHA: head})
}

// Open inserts an MR (no permission checks), stores its head ref and queues its pipeline.
// The target branch must exist and the head must differ from the merge base.
func (s *Store) Open(ctx context.Context, rp *repo.Repo, n NewMR) (*MR, error) {
	g := s.Git(rp)
	tip, err := g.ResolveRef(ctx, "refs/heads/"+n.TargetBranch)
	if err != nil {
		return nil, user.InvalidError("target branch " + n.TargetBranch + " does not exist")
	}
	base, err := g.MergeBase(ctx, tip, n.HeadSHA)
	if err != nil {
		base = ""
	}
	if base == n.HeadSHA {
		return nil, user.InvalidError("nothing to merge: the target branch already contains these commits")
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	iid, err := issue.NextNumber(ctx, tx, rp.ID, CounterKind)
	if err != nil {
		return nil, err
	}
	var author *int64
	if n.AuthorID != 0 {
		author = &n.AuthorID
	}
	state := "open"
	if n.State != "" {
		state = n.State
	}
	var tok *string
	if n.EditTokenHash != "" {
		tok = &n.EditTokenHash
	}
	if err := tx.QueryRow(ctx, `INSERT INTO merge_requests (repo_id, iid, author_id, anon_name, anon_email, edit_token_hash, title, description,
		source_branch, target_branch, topic, head_sha, base_sha, state, source) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15) RETURNING id`,
		rp.ID, iid, author, n.AnonName, n.AnonEmail, tok, n.Title, n.Description, n.SourceBranch, n.TargetBranch, n.Topic,
		n.HeadSHA, base, state, n.Source).Scan(new(int64)); err != nil {
		return nil, err
	}
	if err := g.UpdateRef(ctx, HeadRef(iid), n.HeadSHA, ""); err != nil {
		return nil, fmt.Errorf("store head ref: %w", err)
	}
	if err := queueTrigger(ctx, tx, rp.ID, iid, base, n.HeadSHA, author, n.Source); err != nil {
		g.DeleteRef(ctx, HeadRef(iid), "")
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		g.DeleteRef(ctx, HeadRef(iid), "")
		return nil, err
	}
	return s.Get(ctx, rp.ID, iid)
}

// queueTrigger asks the server to run an merge_request_event pipeline for the MR head. Anonymous MRs
// never start pipelines automatically (§8.2), so nothing is queued for them.
func queueTrigger(ctx context.Context, tx pgx.Tx, repoID, iid int64, base, head string, author *int64, source string) error {
	if source == "anonymous" {
		return nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO pipeline_triggers (repo_id, ref, old_sha, new_sha, user_id, mr_id)
		SELECT $1, $2, $3, $4, $5, id FROM merge_requests WHERE repo_id=$1 AND iid=$6`,
		repoID, HeadRef(iid), base, head, author, iid); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `SELECT pg_notify('gitpit_pipelines', '')`)
	return err
}

// UpdateHead moves an open MR to a new head commit (a new push) and queues a pipeline. Trusted caller.
func (s *Store) UpdateHead(ctx context.Context, rp *repo.Repo, m *MR, sha string) error {
	if sha == m.HeadSHA {
		return nil
	}
	g := s.Git(rp)
	base := ""
	if tip, err := g.ResolveRef(ctx, "refs/heads/"+m.TargetBranch); err == nil {
		base, _ = g.MergeBase(ctx, tip, sha)
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE merge_requests SET head_sha=$2, base_sha=$3, updated_at=now() WHERE id=$1`, m.ID, sha, base); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO mr_comments (mr_id, author_id, anon_name, kind, body, commit_sha) VALUES ($1,$2,'','updated',$3,$4)`,
		m.ID, m.AuthorID, short(m.HeadSHA)+" → "+short(sha), sha); err != nil {
		return err
	}
	if err := g.UpdateRef(ctx, HeadRef(m.IID), sha, ""); err != nil {
		return fmt.Errorf("store head ref: %w", err)
	}
	if err := queueTrigger(ctx, tx, rp.ID, m.IID, base, sha, m.AuthorID, m.Source); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	m.HeadSHA = sha
	return nil
}

func short(sha string) string { return sha[:min(7, len(sha))] }

// FindOpenByTopic is the MR a push with the same topic updates: same repo, author, target, still open.
func (s *Store) FindOpenByTopic(ctx context.Context, repoID, authorID int64, target, topic string) (*MR, error) {
	return s.one(ctx, `WHERE m.repo_id=$1 AND m.topic=$2 AND m.topic<>'' AND m.author_id=$3 AND m.target_branch=$4 AND m.state='open' ORDER BY m.iid DESC LIMIT 1`,
		repoID, topic, authorID, target)
}

// SyncBranch moves open web MRs whose source branch is `branch` to its new tip (post-receive hook).
func (s *Store) SyncBranch(ctx context.Context, rp *repo.Repo, branch string) error {
	rows, err := s.DB.Query(ctx, `SELECT iid FROM merge_requests WHERE repo_id=$1 AND state='open' AND source_branch=$2`, rp.ID, branch)
	if err != nil {
		return err
	}
	iids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, iid := range iids {
		m, err := s.Get(ctx, rp.ID, iid)
		if err != nil {
			return err
		}
		if err := s.syncOne(ctx, rp, m); err != nil {
			slog.Warn("sync merge request", "iid", iid, "err", err)
		}
	}
	return nil
}

// syncOne makes a web MR follow its source branch (no-op for push MRs or when the branch is gone).
func (s *Store) syncOne(ctx context.Context, rp *repo.Repo, m *MR) error {
	if m.SourceBranch == "" || m.State != "open" {
		return nil
	}
	tip, err := s.Git(rp).ResolveRef(ctx, "refs/heads/"+m.SourceBranch)
	if err != nil {
		return nil
	}
	return s.UpdateHead(ctx, rp, m, tip)
}

const mrCols = `m.id, m.repo_id, m.iid, m.author_id, COALESCE(au.username, NULLIF(m.anon_name,''), 'anonymous'), m.anon_email,
	m.title, m.description, m.source_branch, m.target_branch, m.topic, m.head_sha, m.base_sha, m.state, m.source,
	COALESCE(mb.username,''), m.merge_sha, m.merged_at, m.created_at, m.updated_at,
	(SELECT count(*) FROM mr_comments c WHERE c.mr_id=m.id AND c.kind='comment'),
	(SELECT count(*) FROM mr_approvals a WHERE a.mr_id=m.id)`

const mrFrom = ` FROM merge_requests m LEFT JOIN users au ON au.id=m.author_id LEFT JOIN users mb ON mb.id=m.merged_by`

func scanMR(row pgx.Row) (*MR, error) {
	m := &MR{}
	err := row.Scan(&m.ID, &m.RepoID, &m.IID, &m.AuthorID, &m.Author, &m.AnonEmail, &m.Title, &m.Description, &m.SourceBranch,
		&m.TargetBranch, &m.Topic, &m.HeadSHA, &m.BaseSHA, &m.State, &m.Source, &m.MergedBy, &m.MergeSHA, &m.MergedAt,
		&m.CreatedAt, &m.UpdatedAt, &m.Comments, &m.Approvals)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return m, err
}

func (s *Store) one(ctx context.Context, where string, args ...any) (*MR, error) {
	return scanMR(s.DB.QueryRow(ctx, `SELECT `+mrCols+mrFrom+` `+where, args...))
}

func (s *Store) Get(ctx context.Context, repoID, iid int64) (*MR, error) {
	return s.one(ctx, `WHERE m.repo_id=$1 AND m.iid=$2`, repoID, iid)
}

// Filter for List. State "" means open; "pending_review" MRs are never listed (M10b moderation queue).
type Filter struct {
	State, Author, Query string
	Page                 int // 1-based
}

const PerPage = 25

type Result struct {
	MRs                  []*MR
	Open, Merged, Closed int
	Page                 int
	HasNext              bool
}

// List runs two queries regardless of page size: tab counts and the page (author, counts inline).
func (s *Store) List(ctx context.Context, repoID int64, f Filter) (*Result, error) {
	if f.State != "closed" && f.State != "merged" {
		f.State = "open"
	}
	f.Page = max(f.Page, 1)
	const where = ` WHERE m.repo_id=$1 AND ($2='' OR au.username=$2) AND ($3='' OR m.search @@ websearch_to_tsquery('english', $3))`
	res := &Result{Page: f.Page}
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FILTER (WHERE m.state='open'), count(*) FILTER (WHERE m.state='merged'),
		count(*) FILTER (WHERE m.state='closed')`+mrFrom+where, repoID, f.Author, f.Query).Scan(&res.Open, &res.Merged, &res.Closed); err != nil {
		return nil, err
	}
	total := map[string]int{"open": res.Open, "merged": res.Merged, "closed": res.Closed}[f.State]
	res.HasNext = total > f.Page*PerPage
	rows, err := s.DB.Query(ctx, `SELECT `+mrCols+mrFrom+where+` AND m.state=$4 ORDER BY m.iid DESC LIMIT $5 OFFSET $6`,
		repoID, f.Author, f.Query, f.State, PerPage, (f.Page-1)*PerPage)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		m, err := scanMR(rows)
		if err != nil {
			return nil, err
		}
		res.MRs = append(res.MRs, m)
	}
	return res, rows.Err()
}

// ---- comments

type Comment struct {
	ID, MRID  int64
	AuthorID  *int64
	Author    string
	Kind      string // comment | closed | reopened | merged | updated
	Body      string
	Path      string
	Line      int
	Side      string // old | new
	CommitSHA string
	CreatedAt time.Time
}

func (s *Store) Comments(ctx context.Context, mrID int64) ([]*Comment, error) {
	rows, err := s.DB.Query(ctx, `SELECT c.id, c.mr_id, c.author_id, COALESCE(u.username, NULLIF(c.anon_name,''), 'anonymous'), c.kind, c.body,
		c.path, c.line, c.side, c.commit_sha, c.created_at FROM mr_comments c LEFT JOIN users u ON u.id=c.author_id
		WHERE c.mr_id=$1 ORDER BY c.id`, mrID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Comment
	for rows.Next() {
		c := &Comment{}
		if err := rows.Scan(&c.ID, &c.MRID, &c.AuthorID, &c.Author, &c.Kind, &c.Body, &c.Path, &c.Line, &c.Side, &c.CommitSHA, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CommentIn: Path == "" is a conversation comment, otherwise an inline one on Path:Line of Side ("old"|"new").
type CommentIn struct {
	Body, Path, Side string
	Line             int
}

// Comment adds a comment; any logged-in reader may comment on a visible MR.
func (s *Store) Comment(ctx context.Context, u *user.User, rp *repo.Repo, iid int64, in CommentIn) error {
	if !canUse(u, rp) {
		return ErrForbidden
	}
	m, err := s.Get(ctx, rp.ID, iid)
	if err != nil {
		return err
	}
	if m.State == "pending_review" && !repo.Can(u, rp, repo.Write) {
		return ErrNotFound
	}
	if strings.TrimSpace(in.Body) == "" {
		return user.InvalidError("comment is empty")
	}
	if len(in.Body) > maxBody {
		return user.InvalidError("text is too long")
	}
	if in.Path != "" {
		if in.Line < 1 || (in.Side != "old" && in.Side != "new") || len(in.Path) > 4096 {
			return user.InvalidError("invalid inline comment position")
		}
	} else {
		in.Line, in.Side = 0, ""
	}
	_, err = s.DB.Exec(ctx, `INSERT INTO mr_comments (mr_id, author_id, body, path, line, side, commit_sha) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		m.ID, u.ID, in.Body, in.Path, in.Line, in.Side, m.HeadSHA)
	return err
}

// ---- approvals

// Approvers lists usernames that approved the MR.
func (s *Store) Approvers(ctx context.Context, mrID int64) ([]string, error) {
	rows, err := s.DB.Query(ctx, `SELECT u.username FROM mr_approvals a JOIN users u ON u.id=a.user_id WHERE a.mr_id=$1 ORDER BY a.created_at`, mrID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Approve (on) or withdraw (off) the user's approval. Needs write access; authors cannot approve their own MR.
func (s *Store) Approve(ctx context.Context, u *user.User, rp *repo.Repo, iid int64, on bool) error {
	if !canUse(u, rp) || !repo.Can(u, rp, repo.Write) {
		return ErrForbidden
	}
	m, err := s.Get(ctx, rp.ID, iid)
	if err != nil {
		return err
	}
	if m.State != "open" {
		return user.InvalidError("merge request is not open")
	}
	if m.AuthorID != nil && *m.AuthorID == u.ID {
		return user.InvalidError("you cannot approve your own merge request")
	}
	if on {
		_, err = s.DB.Exec(ctx, `INSERT INTO mr_approvals (mr_id, user_id) VALUES ($1,$2) ON CONFLICT DO NOTHING`, m.ID, u.ID)
	} else {
		_, err = s.DB.Exec(ctx, `DELETE FROM mr_approvals WHERE mr_id=$1 AND user_id=$2`, m.ID, u.ID)
	}
	return err
}

// ---- close / reopen

// SetClosed closes (true) or reopens (false) an MR; the author or a writer may.
func (s *Store) SetClosed(ctx context.Context, u *user.User, rp *repo.Repo, iid int64, closed bool) error {
	if !canUse(u, rp) {
		return ErrForbidden
	}
	m, err := s.Get(ctx, rp.ID, iid)
	if err != nil {
		return err
	}
	if !(m.AuthorID != nil && *m.AuthorID == u.ID) && !repo.Can(u, rp, repo.Write) {
		return ErrForbidden
	}
	from, to, kind := "closed", "open", "reopened"
	if closed {
		from, to, kind = "open", "closed", "closed"
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `UPDATE merge_requests SET state=$3, updated_at=now() WHERE id=$1 AND state=$2`, m.ID, from, to)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return user.InvalidError("merge request is already " + m.State)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO mr_comments (mr_id, author_id, kind) VALUES ($1,$2,$3)`, m.ID, u.ID, kind); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---- merge

type MergeOpts struct {
	Strategy     string // "" = the repo's mr_merge_strategy
	DeleteSource bool
}

// Merge merges an open MR into its target branch. Writers only. The target ref moves with a
// compare-and-swap (update-ref <ref> <new> <old>), so a concurrent push makes the merge fail instead of being lost.
// Branch protection: require_pipeline is checked here; no required approvals.
func (s *Store) Merge(ctx context.Context, u *user.User, rp *repo.Repo, iid int64, o MergeOpts) error {
	if !canUse(u, rp) || !repo.Can(u, rp, repo.Write) {
		return ErrForbidden
	}
	if o.Strategy == "" {
		o.Strategy = rp.MRMergeStrategy
	}
	if o.Strategy != "merge" && o.Strategy != "squash" && o.Strategy != "rebase" {
		return user.InvalidError("merge strategy must be merge, squash or rebase")
	}
	m, err := s.Get(ctx, rp.ID, iid)
	if err != nil {
		return err
	}
	if m.State != "open" {
		return user.InvalidError("merge request is not open")
	}
	if err := s.syncOne(ctx, rp, m); err != nil {
		return err
	}
	if err := s.checkMergeProtection(ctx, rp, m); err != nil {
		return err
	}
	g := s.Git(rp)
	targetRef := "refs/heads/" + m.TargetBranch
	tip, err := g.ResolveRef(ctx, targetRef)
	if err != nil {
		return user.InvalidError("target branch " + m.TargetBranch + " no longer exists")
	}
	if base, err := g.MergeBase(ctx, tip, m.HeadSHA); err == nil && base == m.HeadSHA {
		return user.InvalidError("nothing to merge: the target branch already contains these commits")
	}
	email := u.Email
	if email == "" {
		email = u.Username + "@users.noreply.gitpit"
	}
	msg := fmt.Sprintf("Merge merge request !%d: %s", m.IID, m.Title)
	if o.Strategy == "squash" {
		msg = m.Title + "\n\n" + strings.TrimSpace(m.Description)
	}
	// The head (not the branch) is the source: it is what was reviewed. `git replay` only handles local
	// branches, so a rebase gets a throwaway branch at the head.
	src := HeadRef(m.IID)
	if o.Strategy == "rebase" {
		src = "refs/heads/gitpit-tmp/mr-" + strconv.FormatInt(m.IID, 10)
		if err := g.UpdateRef(ctx, src, m.HeadSHA, ""); err != nil {
			return err
		}
		defer g.DeleteRef(context.WithoutCancel(ctx), src, "")
	}
	sha, err := g.Merge(ctx, o.Strategy, tip, src, strings.TrimSpace(msg), git.Ident{Name: u.Username, Email: email})
	if errors.Is(err, git.ErrConflict) {
		return user.InvalidError("cannot merge: conflicts in " + strings.TrimPrefix(err.Error(), git.ErrConflict.Error()+": "))
	}
	if err != nil {
		return fmt.Errorf("merge !%d: %w", m.IID, err)
	}
	if err := g.UpdateRef(ctx, targetRef, sha, tip); err != nil {
		return user.InvalidError("the target branch changed while merging, please try again")
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE merge_requests SET state='merged', merged_by=$2, merged_at=now(), merge_sha=$3, updated_at=now() WHERE id=$1`, m.ID, u.ID, sha); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO mr_comments (mr_id, author_id, kind, body, commit_sha) VALUES ($1,$2,'merged',$3,$4)`, m.ID, u.ID, o.Strategy, sha); err != nil {
		return err
	}
	// The target branch moved: run its push pipeline like a normal push would.
	if _, err := tx.Exec(ctx, `INSERT INTO pipeline_triggers (repo_id, ref, old_sha, new_sha, user_id) VALUES ($1,$2,$3,$4,$5)`, rp.ID, targetRef, tip, sha, u.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_notify('gitpit_pipelines', '')`); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("record merge !%d (target already moved to %s): %w", m.IID, sha, err)
	}
	if o.DeleteSource && m.SourceBranch != "" && m.SourceBranch != rp.DefaultBranch && m.SourceBranch != m.TargetBranch {
		// Compare-and-swap on the merged head: a newer push to the branch is kept.
		if err := g.DeleteRef(ctx, "refs/heads/"+m.SourceBranch, m.HeadSHA); err != nil {
			slog.Warn("delete source branch after merge", "mr", m.IID, "err", err)
		}
	}
	return nil
}

// ---- pipeline

// PipelineRef is the latest pipeline of an MR head.
type PipelineRef struct {
	ID          int64
	Status, SHA string
}

// Pipeline returns the newest merge_request_event pipeline of the MR, nil when there is none.
func (s *Store) Pipeline(ctx context.Context, repoID, iid int64) (*PipelineRef, error) {
	p := &PipelineRef{}
	err := s.DB.QueryRow(ctx, `SELECT id, status, sha FROM pipelines WHERE repo_id=$1 AND ref=$2 AND source='merge_request_event'
		ORDER BY id DESC LIMIT 1`, repoID, HeadRef(iid)).Scan(&p.ID, &p.Status, &p.SHA)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return p, err
}

// checkMergeProtection: when the target branch requires a pipeline, the newest push/MR pipeline of the head must be successful.
func (s *Store) checkMergeProtection(ctx context.Context, rp *repo.Repo, m *MR) error {
	p, ok, err := repo.ProtectionFor(ctx, s.DB, rp.ID, m.TargetBranch)
	if err != nil || !ok || !p.RequirePipeline {
		return err
	}
	var status string
	err = s.DB.QueryRow(ctx, `SELECT status FROM pipelines WHERE repo_id=$1 AND sha=$2 AND source IN ('merge_request_event','push')
		ORDER BY id DESC LIMIT 1`, rp.ID, m.HeadSHA).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return user.InvalidError("branch " + m.TargetBranch + " requires a successful pipeline, but this merge request has none for its latest commit")
	}
	if err != nil {
		return err
	}
	if status != "success" {
		return user.InvalidError("branch " + m.TargetBranch + " requires a successful pipeline, but the latest one is " + status)
	}
	return nil
}
