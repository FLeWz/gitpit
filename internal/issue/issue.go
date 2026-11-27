// Package issue holds issues, comments and labels. Every mutating function takes the acting
// user and the repo (as loaded for that user) and enforces permissions itself via repo.Can.
package issue

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"gitpit/internal/repo"
	"gitpit/internal/user"
)

var (
	ErrNotFound  = errors.New("not found")
	ErrForbidden = errors.New("forbidden")
)

// CounterKind is the repo_counters.kind for issue numbers (merge requests use "mr").
const CounterKind = "issue"

type Store struct{ DB *pgxpool.Pool }

type Label struct {
	ID          int64
	Name, Color string
}

type Issue struct {
	ID, RepoID, Number   int64
	AuthorID             int64
	Author               string
	Title, Body, State   string
	AssigneeID           *int64
	Assignee             string // "" when unassigned
	CreatedAt, UpdatedAt time.Time
	ClosedAt             *time.Time
	Comments             int
	Labels               []Label
}

type Comment struct {
	ID, IssueID, AuthorID int64
	Author, Body          string
	CreatedAt, UpdatedAt  time.Time
}

// Filter for List. Empty fields don't filter; State "" means open.
type Filter struct {
	State, Label, Assignee, Author, Query string
	Page                                  int // 1-based
}

const PerPage = 25

type Result struct {
	Issues       []*Issue
	Open, Closed int // counts under all other filters (the state tabs)
	Page         int
	HasNext      bool
}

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

// canUse: logged-in, can read, issues on, repo not archived.
func canUse(u *user.User, rp *repo.Repo) bool {
	return u != nil && rp.IssuesEnabled && !rp.Archived && repo.Can(u, rp, repo.Read)
}

func canEdit(u *user.User, rp *repo.Repo, authorID int64) bool {
	return canUse(u, rp) && (u.ID == authorID || repo.Can(u, rp, repo.Write))
}

func (s *Store) Create(ctx context.Context, u *user.User, rp *repo.Repo, title, body string) (*Issue, error) {
	if !canUse(u, rp) {
		return nil, ErrForbidden
	}
	title, body, err := clean(title, body)
	if err != nil {
		return nil, err
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	n, err := NextNumber(ctx, tx, rp.ID, CounterKind)
	if err != nil {
		return nil, err
	}
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO issues (repo_id, number, author_id, title, body) VALUES ($1,$2,$3,$4,$5) RETURNING id`,
		rp.ID, n, u.ID, title, body).Scan(&id); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.Get(ctx, rp.ID, n)
}

// NextNumber allocates the next per-repo number of kind. Call it inside the tx that inserts the
// numbered row: the counter row stays locked until commit, so numbers are gap-free and unique.
func NextNumber(ctx context.Context, tx interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, repoID int64, kind string) (n int64, err error) {
	err = tx.QueryRow(ctx, `INSERT INTO repo_counters (repo_id, kind, next) VALUES ($1,$2,2)
		ON CONFLICT (repo_id, kind) DO UPDATE SET next = repo_counters.next + 1 RETURNING next - 1`, repoID, kind).Scan(&n)
	return
}

const issueCols = `i.id, i.repo_id, i.number, i.author_id, au.username, i.title, i.body, i.state, i.assignee_id, COALESCE(asg.username,''),
	i.created_at, i.updated_at, i.closed_at,
	(SELECT count(*) FROM issue_comments c WHERE c.issue_id=i.id),
	COALESCE((SELECT json_agg(json_build_object('id', l.id, 'n', l.name, 'c', l.color) ORDER BY l.name)
		FROM issue_labels il JOIN labels l ON l.id=il.label_id WHERE il.issue_id=i.id), '[]')`

const issueFrom = ` FROM issues i JOIN users au ON au.id=i.author_id LEFT JOIN users asg ON asg.id=i.assignee_id`

func scanIssue(row pgx.Row) (*Issue, error) {
	i := &Issue{}
	var labels []byte
	if err := row.Scan(&i.ID, &i.RepoID, &i.Number, &i.AuthorID, &i.Author, &i.Title, &i.Body, &i.State, &i.AssigneeID, &i.Assignee,
		&i.CreatedAt, &i.UpdatedAt, &i.ClosedAt, &i.Comments, &labels); err != nil {
		return nil, err
	}
	var raw []struct {
		ID int64
		N  string `json:"n"`
		C  string `json:"c"`
	}
	if err := json.Unmarshal(labels, &raw); err != nil {
		return nil, err
	}
	for _, l := range raw {
		i.Labels = append(i.Labels, Label{ID: l.ID, Name: l.N, Color: l.C})
	}
	return i, nil
}

func (s *Store) Get(ctx context.Context, repoID, number int64) (*Issue, error) {
	i, err := scanIssue(s.DB.QueryRow(ctx, `SELECT `+issueCols+issueFrom+` WHERE i.repo_id=$1 AND i.number=$2`, repoID, number))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return i, err
}

// List runs two queries regardless of page size: the page (labels, assignee, comment count inline) and the tab counts.
func (s *Store) List(ctx context.Context, repoID int64, f Filter) (*Result, error) {
	if f.State != "closed" {
		f.State = "open"
	}
	if f.Page < 1 {
		f.Page = 1
	}
	const where = ` WHERE i.repo_id=$1
		AND ($2='' OR au.username=$2) AND ($3='' OR asg.username=$3)
		AND ($4='' OR EXISTS (SELECT 1 FROM issue_labels il JOIN labels l ON l.id=il.label_id WHERE il.issue_id=i.id AND l.name=$4))
		AND ($5='' OR i.search @@ websearch_to_tsquery('english', $5))`
	res := &Result{Page: f.Page}
	err := s.DB.QueryRow(ctx, `SELECT count(*) FILTER (WHERE i.state='open'), count(*) FILTER (WHERE i.state='closed')`+issueFrom+where,
		repoID, f.Author, f.Assignee, f.Label, f.Query).Scan(&res.Open, &res.Closed)
	if err != nil {
		return nil, err
	}
	total := res.Open
	if f.State == "closed" {
		total = res.Closed
	}
	res.HasNext = total > f.Page*PerPage
	rows, err := s.DB.Query(ctx, `SELECT `+issueCols+issueFrom+where+` AND i.state=$6 ORDER BY i.number DESC LIMIT $7 OFFSET $8`,
		repoID, f.Author, f.Assignee, f.Label, f.Query, f.State, PerPage, (f.Page-1)*PerPage)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		i, err := scanIssue(rows)
		if err != nil {
			return nil, err
		}
		res.Issues = append(res.Issues, i)
	}
	return res, rows.Err()
}

// mutate loads the issue, checks the permission and runs one UPDATE.
func (s *Store) mutate(ctx context.Context, u *user.User, rp *repo.Repo, number int64, needWrite bool, sql string, args ...any) error {
	i, err := s.Get(ctx, rp.ID, number)
	if err != nil {
		return err
	}
	if needWrite && !(canUse(u, rp) && repo.Can(u, rp, repo.Write)) || !canEdit(u, rp, i.AuthorID) {
		return ErrForbidden
	}
	_, err = s.DB.Exec(ctx, sql, append([]any{i.ID}, args...)...)
	return err
}

// Update edits title and body (author or write access).
func (s *Store) Update(ctx context.Context, u *user.User, rp *repo.Repo, number int64, title, body string) error {
	title, body, err := clean(title, body)
	if err != nil {
		return err
	}
	return s.mutate(ctx, u, rp, number, false, `UPDATE issues SET title=$2, body=$3, updated_at=now() WHERE id=$1`, title, body)
}

func (s *Store) setState(ctx context.Context, u *user.User, rp *repo.Repo, number int64, state string) error {
	return s.mutate(ctx, u, rp, number, false,
		`UPDATE issues SET state=$2, closed_at=CASE WHEN $2='closed' THEN now() END, updated_at=now() WHERE id=$1`, state)
}

// Close and Reopen: author or write access.
func (s *Store) Close(ctx context.Context, u *user.User, rp *repo.Repo, number int64) error {
	return s.setState(ctx, u, rp, number, "closed")
}
func (s *Store) Reopen(ctx context.Context, u *user.User, rp *repo.Repo, number int64) error {
	return s.setState(ctx, u, rp, number, "open")
}

// Assignable lists who may be assigned: the owner and write/admin collaborators.
func (s *Store) Assignable(ctx context.Context, rp *repo.Repo) ([]user.User, error) {
	rows, err := s.DB.Query(ctx, `SELECT u.id, u.username FROM users u WHERE NOT u.disabled AND (u.id=$2 OR EXISTS
		(SELECT 1 FROM repo_collaborators c WHERE c.repo_id=$1 AND c.user_id=u.id AND c.level IN ('write','admin'))) ORDER BY lower(u.username)`, rp.ID, rp.OwnerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []user.User
	for rows.Next() {
		var x user.User
		if err := rows.Scan(&x.ID, &x.Username); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// SetAssignee needs write access; assigneeID 0 unassigns, anyone else must be Assignable.
func (s *Store) SetAssignee(ctx context.Context, u *user.User, rp *repo.Repo, number, assigneeID int64) error {
	var arg *int64
	if assigneeID != 0 {
		ok, err := s.Assignable(ctx, rp)
		if err != nil {
			return err
		}
		found := false
		for _, a := range ok {
			found = found || a.ID == assigneeID
		}
		if !found {
			return user.InvalidError("that user cannot be assigned")
		}
		arg = &assigneeID
	}
	return s.mutate(ctx, u, rp, number, true, `UPDATE issues SET assignee_id=$2, updated_at=now() WHERE id=$1`, arg)
}

// ---- comments

func (s *Store) Comments(ctx context.Context, issueID int64) ([]*Comment, error) {
	rows, err := s.DB.Query(ctx, `SELECT c.id, c.issue_id, c.author_id, u.username, c.body, c.created_at, c.updated_at
		FROM issue_comments c JOIN users u ON u.id=c.author_id WHERE c.issue_id=$1 ORDER BY c.id`, issueID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Comment
	for rows.Next() {
		c := &Comment{}
		if err := rows.Scan(&c.ID, &c.IssueID, &c.AuthorID, &c.Author, &c.Body, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) AddComment(ctx context.Context, u *user.User, rp *repo.Repo, number int64, body string) error {
	if !canUse(u, rp) {
		return ErrForbidden
	}
	if strings.TrimSpace(body) == "" {
		return user.InvalidError("comment is empty")
	}
	if len(body) > maxBody {
		return user.InvalidError("text is too long")
	}
	i, err := s.Get(ctx, rp.ID, number)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx, `WITH c AS (INSERT INTO issue_comments (issue_id, author_id, body) VALUES ($1,$2,$3))
		UPDATE issues SET updated_at=now() WHERE id=$1`, i.ID, u.ID, body)
	return err
}

// comment access: its author or a repo admin, never on an archived repo or with issues off.
func (s *Store) commentOp(ctx context.Context, u *user.User, rp *repo.Repo, number, commentID int64, sql string, args ...any) error {
	var author int64
	err := s.DB.QueryRow(ctx, `SELECT c.author_id FROM issue_comments c JOIN issues i ON i.id=c.issue_id
		WHERE c.id=$1 AND i.repo_id=$2 AND i.number=$3`, commentID, rp.ID, number).Scan(&author)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if !canUse(u, rp) || u.ID != author && !repo.Can(u, rp, repo.Admin) {
		return ErrForbidden
	}
	_, err = s.DB.Exec(ctx, sql, append([]any{commentID}, args...)...)
	return err
}

func (s *Store) EditComment(ctx context.Context, u *user.User, rp *repo.Repo, number, commentID int64, body string) error {
	if strings.TrimSpace(body) == "" {
		return user.InvalidError("comment is empty")
	}
	if len(body) > maxBody {
		return user.InvalidError("text is too long")
	}
	return s.commentOp(ctx, u, rp, number, commentID, `UPDATE issue_comments SET body=$2, updated_at=now() WHERE id=$1`, body)
}

func (s *Store) DeleteComment(ctx context.Context, u *user.User, rp *repo.Repo, number, commentID int64) error {
	return s.commentOp(ctx, u, rp, number, commentID, `DELETE FROM issue_comments WHERE id=$1`)
}

// ---- labels (write access; reading them is free for anyone who can read the repo)

var colorRe = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

func (s *Store) Labels(ctx context.Context, repoID int64) ([]Label, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, name, color FROM labels WHERE repo_id=$1 ORDER BY lower(name)`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Label
	for rows.Next() {
		var l Label
		if err := rows.Scan(&l.ID, &l.Name, &l.Color); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func canLabel(u *user.User, rp *repo.Repo) bool {
	return canUse(u, rp) && repo.Can(u, rp, repo.Write)
}

func checkLabel(name, color string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 50 {
		return "", user.InvalidError("label name must be 1-50 characters")
	}
	if !colorRe.MatchString(color) {
		return "", user.InvalidError("color must look like #1f883d")
	}
	return name, nil
}

var errLabelExists = user.InvalidError("a label with that name already exists")

func labelErr(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return errLabelExists
	}
	return err
}

func (s *Store) CreateLabel(ctx context.Context, u *user.User, rp *repo.Repo, name, color string) error {
	if !canLabel(u, rp) {
		return ErrForbidden
	}
	name, err := checkLabel(name, color)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx, `INSERT INTO labels (repo_id, name, color) VALUES ($1,$2,$3)`, rp.ID, name, color)
	return labelErr(err)
}

func (s *Store) UpdateLabel(ctx context.Context, u *user.User, rp *repo.Repo, id int64, name, color string) error {
	if !canLabel(u, rp) {
		return ErrForbidden
	}
	name, err := checkLabel(name, color)
	if err != nil {
		return err
	}
	tag, err := s.DB.Exec(ctx, `UPDATE labels SET name=$3, color=$4 WHERE id=$1 AND repo_id=$2`, id, rp.ID, name, color)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return labelErr(err)
}

func (s *Store) DeleteLabel(ctx context.Context, u *user.User, rp *repo.Repo, id int64) error {
	if !canLabel(u, rp) {
		return ErrForbidden
	}
	tag, err := s.DB.Exec(ctx, `DELETE FROM labels WHERE id=$1 AND repo_id=$2`, id, rp.ID)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// Attach adds a repo label to an issue (idempotent); Detach removes it.
func (s *Store) Attach(ctx context.Context, u *user.User, rp *repo.Repo, number, labelID int64) error {
	if !canLabel(u, rp) {
		return ErrForbidden
	}
	tag, err := s.DB.Exec(ctx, `INSERT INTO issue_labels (issue_id, label_id) SELECT i.id, l.id FROM issues i, labels l
		WHERE i.repo_id=$1 AND i.number=$2 AND l.repo_id=$1 AND l.id=$3 ON CONFLICT DO NOTHING`, rp.ID, number, labelID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 { // already attached, or issue/label missing
		if _, err := s.Get(ctx, rp.ID, number); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Detach(ctx context.Context, u *user.User, rp *repo.Repo, number, labelID int64) error {
	if !canLabel(u, rp) {
		return ErrForbidden
	}
	_, err := s.DB.Exec(ctx, `DELETE FROM issue_labels WHERE label_id=$3 AND issue_id=(SELECT id FROM issues WHERE repo_id=$1 AND number=$2)`, rp.ID, number, labelID)
	return err
}
