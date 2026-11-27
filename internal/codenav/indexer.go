package codenav

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"gitpit/internal/git"
	"gitpit/internal/repo"
)

const (
	searchMax = 256 << 10 // larger files get symbols but no searchable text (tsvector limit)
	keepDone  = 10        // commit mappings kept per repo
	batchSize = 500
)

// Store holds the symbol index and runs the background indexer (one worker, low priority).
type Store struct {
	DB     *pgxpool.Pool
	Repos  *repo.Store
	Parsed atomic.Int64 // files parsed with tree-sitter (tests assert incrementality)
	kick   chan struct{}
}

func NewStore(db *pgxpool.Pool, repos *repo.Store) *Store {
	return &Store{DB: db, Repos: repos, kick: make(chan struct{}, 1)}
}

func (s *Store) wake() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// Run is the worker: LISTEN gitpit_index, catch-up for repos never indexed, then drain the queue.
func (s *Store) Run(ctx context.Context) {
	s.DB.Exec(ctx, `UPDATE index_state SET status='queued' WHERE status='indexing'`) // crashed mid-run
	go s.listen(ctx)
	s.catchUp(ctx)
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		s.Drain(ctx)
		select {
		case <-ctx.Done():
			return
		case <-s.kick:
		case <-tick.C:
		}
	}
}

func (s *Store) listen(ctx context.Context) {
	for ctx.Err() == nil {
		if err := s.listenOnce(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("codenav listener lost, reconnecting", "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
			}
		}
	}
}

func (s *Store) listenOnce(ctx context.Context) error {
	conn, err := pgx.ConnectConfig(ctx, s.DB.Config().ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	if _, err := conn.Exec(ctx, `LISTEN gitpit_index`); err != nil {
		return err
	}
	s.wake() // may have missed notifications
	for {
		if _, err := conn.WaitForNotification(ctx); err != nil {
			return err
		}
		s.wake()
	}
}

// catchUp queues the default-branch head of every repo that has no index state yet.
func (s *Store) catchUp(ctx context.Context) {
	rows, err := s.DB.Query(ctx, `SELECT r.id, o.username, r.name, r.default_branch FROM repos r JOIN users o ON o.id=r.owner_id
		WHERE NOT EXISTS (SELECT 1 FROM index_state i WHERE i.repo_id=r.id)`)
	if err != nil {
		slog.Error("codenav catch-up", "err", err)
		return
	}
	type rr struct {
		id             int64
		owner, name, b string
	}
	var rs []rr
	for rows.Next() {
		var x rr
		if rows.Scan(&x.id, &x.owner, &x.name, &x.b) == nil {
			rs = append(rs, x)
		}
	}
	rows.Close()
	for _, x := range rs {
		g := s.Repos.Git(&repo.Repo{Owner: x.owner, Name: x.name})
		if sha, err := g.ResolveRef(ctx, x.b); err == nil { // empty repos have none yet
			s.Ensure(ctx, x.id, sha)
		}
	}
}

// Ensure queues commit sha for indexing if unknown and returns its status
// (queued, indexing, done, error). Used for on-demand indexing of non-default refs.
func (s *Store) Ensure(ctx context.Context, repoID int64, sha string) (string, error) {
	tag, err := s.DB.Exec(ctx, `INSERT INTO index_state (repo_id, commit_sha) VALUES ($1,$2) ON CONFLICT DO NOTHING`, repoID, sha)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() > 0 {
		s.DB.Exec(ctx, `SELECT pg_notify('gitpit_index','')`)
		s.wake()
	}
	var st string
	err = s.DB.QueryRow(ctx, `SELECT status FROM index_state WHERE repo_id=$1 AND commit_sha=$2`, repoID, sha).Scan(&st)
	return st, err
}

// Drain turns hook triggers into queue rows, then indexes queued commits until none are left.
func (s *Store) Drain(ctx context.Context) {
	// only pushes to the default branch are indexed eagerly
	_, err := s.DB.Exec(ctx, `WITH d AS (DELETE FROM index_triggers RETURNING repo_id, ref, new_sha)
		INSERT INTO index_state (repo_id, commit_sha) SELECT d.repo_id, d.new_sha FROM d JOIN repos r ON r.id=d.repo_id
		WHERE d.ref='refs/heads/'||r.default_branch ON CONFLICT DO NOTHING`)
	if err != nil {
		slog.Error("codenav triggers", "err", err)
	}
	for ctx.Err() == nil {
		var id int64
		var sha string
		err := s.DB.QueryRow(ctx, `UPDATE index_state SET status='indexing' WHERE (repo_id, commit_sha) =
			(SELECT repo_id, commit_sha FROM index_state WHERE status='queued' ORDER BY created_at LIMIT 1 FOR UPDATE SKIP LOCKED)
			RETURNING repo_id, commit_sha`).Scan(&id, &sha)
		if err != nil {
			return // pgx.ErrNoRows: queue empty
		}
		if err := s.IndexCommit(ctx, id, sha); err != nil {
			slog.Error("codenav index", "repo", id, "commit", sha, "err", err)
		}
	}
}

// IndexCommit indexes one commit synchronously and records the outcome in index_state.
func (s *Store) IndexCommit(ctx context.Context, repoID int64, sha string) error {
	err := s.index(ctx, repoID, sha)
	st, msg := "done", ""
	if err != nil {
		st, msg = "error", err.Error()
	}
	if _, uerr := s.DB.Exec(context.WithoutCancel(ctx), `INSERT INTO index_state (repo_id, commit_sha, status, error, finished_at) VALUES ($1,$2,$3,$4,now())
		ON CONFLICT (repo_id, commit_sha) DO UPDATE SET status=$3, error=$4, finished_at=now()`, repoID, sha, st, msg); uerr != nil && err == nil {
		err = uerr
	}
	if err == nil {
		err = s.prune(ctx, repoID)
	}
	return err
}

func (s *Store) gitFor(ctx context.Context, repoID int64) (git.Repo, error) {
	var owner, name string
	err := s.DB.QueryRow(ctx, `SELECT o.username, r.name FROM repos r JOIN users o ON o.id=r.owner_id WHERE r.id=$1`, repoID).Scan(&owner, &name)
	if err != nil {
		return git.Repo{}, fmt.Errorf("repo %d: %w", repoID, err)
	}
	return s.Repos.Git(&repo.Repo{Owner: owner, Name: name}), nil
}

type fileRow struct{ path, blob string }

func (s *Store) index(ctx context.Context, repoID int64, sha string) error {
	g, err := s.gitFor(ctx, repoID)
	if err != nil {
		return err
	}
	cat, err := g.StartCatBatch(ctx)
	if err != nil {
		return err
	}
	defer cat.Close()
	if _, err := s.DB.Exec(ctx, `DELETE FROM commit_files WHERE repo_id=$1 AND commit_sha=$2`, repoID, sha); err != nil {
		return err
	}
	var batch []git.TreeFile
	flush := func() error {
		err := s.indexBatch(ctx, repoID, sha, cat, batch)
		batch = batch[:0]
		return err
	}
	err = g.WalkBlobs(ctx, sha, func(f git.TreeFile) error {
		if codenavSkip(f) {
			return nil
		}
		if batch = append(batch, f); len(batch) >= batchSize {
			return flush()
		}
		return nil
	})
	if err == nil {
		err = flush()
	}
	return err
}

func codenavSkip(f git.TreeFile) bool { return ShouldSkip(f.Path, f.Size, "") }

// indexBatch indexes the blobs of batch that are new to the repo, then records path->blob for sha.
func (s *Store) indexBatch(ctx context.Context, repoID int64, sha string, cat *git.CatBatch, batch []git.TreeFile) error {
	if len(batch) == 0 {
		return nil
	}
	shas := make([]string, len(batch))
	for i, f := range batch {
		shas[i] = f.SHA
	}
	known := map[string]bool{} // blob -> is_text
	rows, err := s.DB.Query(ctx, `SELECT blob_sha, is_text FROM indexed_blobs WHERE repo_id=$1 AND blob_sha = ANY($2)`, repoID, shas)
	if err != nil {
		return err
	}
	for rows.Next() {
		var b string
		var t bool
		if err := rows.Scan(&b, &t); err != nil {
			rows.Close()
			return err
		}
		known[b] = t
	}
	rows.Close()
	var files [][]any
	for _, f := range batch {
		if _, ok := known[f.SHA]; !ok { // one file at a time, bounded memory
			if err := ctx.Err(); err != nil {
				return err
			}
			text, err := s.indexBlob(ctx, repoID, cat, f)
			if err != nil {
				return fmt.Errorf("index %s: %w", f.Path, err)
			}
			known[f.SHA] = text
			runtime.Gosched()
		}
		if known[f.SHA] {
			files = append(files, []any{repoID, sha, f.Path, f.SHA})
		}
	}
	_, err = s.DB.CopyFrom(ctx, pgx.Identifier{"commit_files"}, []string{"repo_id", "commit_sha", "path", "blob_sha"}, pgx.CopyFromRows(files))
	return err
}

// indexBlob parses and stores one blob. shortcut: the language comes from the first path seen
// with this content, so identical bytes under .js and .ts share one parse.
func (s *Store) indexBlob(ctx context.Context, repoID int64, cat *git.CatBatch, f git.TreeFile) (bool, error) {
	data, err := cat.Blob(f.SHA, MaxFileSize)
	if err != nil {
		return false, err
	}
	head, _, _ := bytes.Cut(data, []byte{'\n'})
	text := !bytes.Contains(data[:min(len(data), 8000)], []byte{0}) && !ShouldSkip(f.Path, f.Size, string(head))
	var tags []Tag
	if text {
		if lang := Detect(f.Path); lang != "" {
			s.Parsed.Add(1)
			if tags, err = Extract(lang, data); err != nil {
				slog.Warn("codenav parse", "path", f.Path, "err", err)
				tags = nil
			}
		}
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var syms [][]any
	for _, t := range tags {
		if len(t.Name) <= 200 && utf8.ValidString(t.Name) {
			syms = append(syms, []any{repoID, f.SHA, t.Name, t.Kind, t.Line, t.Col, t.IsDef})
		}
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"blob_symbols"}, []string{"repo_id", "blob_sha", "name", "kind", "line", "col", "is_def"}, pgx.CopyFromRows(syms)); err != nil {
		return false, err
	}
	if text && len(data) <= searchMax {
		if _, err := tx.Exec(ctx, `INSERT INTO file_content_search (repo_id, blob_sha, content) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`,
			repoID, f.SHA, strings.ToValidUTF8(string(data), "\uFFFD")); err != nil {
			return false, err
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO indexed_blobs (repo_id, blob_sha, is_text) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, repoID, f.SHA, text); err != nil {
		return false, err
	}
	return text, tx.Commit(ctx)
}

// prune keeps the newest keepDone finished commits per repo and drops blob rows nothing references.
func (s *Store) prune(ctx context.Context, repoID int64) error {
	tag, err := s.DB.Exec(ctx, `WITH old AS (DELETE FROM index_state WHERE repo_id=$1 AND commit_sha IN
			(SELECT commit_sha FROM index_state WHERE repo_id=$1 AND status IN ('done','error') ORDER BY finished_at DESC OFFSET $2)
			RETURNING commit_sha)
		DELETE FROM commit_files WHERE repo_id=$1 AND commit_sha IN (SELECT commit_sha FROM old)`, repoID, keepDone)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	for _, t := range []string{"blob_symbols", "file_content_search", "indexed_blobs"} {
		// t is a constant from the list above
		if _, err := s.DB.Exec(ctx, `DELETE FROM `+t+` x WHERE x.repo_id=$1 AND NOT EXISTS
			(SELECT 1 FROM commit_files c WHERE c.repo_id=x.repo_id AND c.blob_sha=x.blob_sha)`, repoID); err != nil {
			return err
		}
	}
	return nil
}
