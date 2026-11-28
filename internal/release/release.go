// Package release holds releases: a git tag + title + markdown notes + uploaded asset files.
// Permissions are the caller's job (repo.Can in the web handlers); this package validates input,
// talks to Postgres, git (tags) and the asset directory <Root>/releases/<repo_id>/<release_id>/<asset_id>.
package release

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"gitpit/internal/git"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

var ErrNotFound = errors.New("release not found")

const (
	PerPage      = 10
	MaxAssetSize = 2 << 30 // per upload request; Store.MaxAsset overrides (tests)
	maxTitle     = 256
	maxBody      = 65536
	maxName      = 255
)

type Store struct {
	DB       *pgxpool.Pool
	Repos    *repo.Store
	Root     string // GITPIT_DATA_DIR
	MaxAsset int64  // 0 = MaxAssetSize
}

type Release struct {
	ID, RepoID, AuthorID int64
	Tag, Title, Body     string
	Author               string
	Draft, Prerelease    bool
	CreatedAt            time.Time
	PublishedAt          *time.Time
	Assets               []*Asset
}

type Asset struct {
	ID, ReleaseID, Size, Downloads int64
	Name, ContentType, SHA256      string
	CreatedAt                      time.Time
}

// Input is the user-editable part of a release. Tag/Target/UseExisting only matter on Create.
type Input struct {
	Tag, Target, Title, Body string
	UseExisting              bool
	Draft, Prerelease        bool
}

var tagRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+/-]*$`)

// ValidTag: git.ValidRef plus a conservative allow-list (git's check-ref-format would also pass more),
// no refs/ prefix, no empty or dotted-leading path components, no .lock suffix.
func ValidTag(tag string) error {
	bad := git.ValidRef(tag) != nil || len(tag) > 200 || !tagRe.MatchString(tag) || strings.HasPrefix(tag, "refs/") ||
		strings.HasSuffix(tag, "/") || strings.HasSuffix(tag, ".") || strings.Contains(tag, "//") ||
		strings.Contains(tag, "/.") || strings.HasSuffix(tag, ".lock") || strings.Contains(tag, ".lock/")
	if bad {
		return user.InvalidError("tag name must be letters, digits and . _ + - / (no leading -, ., refs/ prefix, empty or dotted path parts)")
	}
	return nil
}

func isUnique(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

func clean(in Input) (Input, error) {
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" {
		in.Title = in.Tag
	}
	switch {
	case utf8.RuneCountInString(in.Title) > maxTitle:
		return in, user.InvalidError("title is too long")
	case len(in.Body) > maxBody:
		return in, user.InvalidError("release notes are too long")
	}
	return in, nil
}

// Create makes the release. A new tag is created at Target (default branch when empty); with UseExisting the
// tag must already exist, without it the name must be free. The tag and the row are created together: a failed
// insert (duplicate release) leaves no tag behind.
func (s *Store) Create(ctx context.Context, rp *repo.Repo, authorID int64, in Input) (*Release, error) {
	if err := ValidTag(in.Tag); err != nil {
		return nil, err
	}
	in, err := clean(in)
	if err != nil {
		return nil, err
	}
	g := s.Repos.Git(rp)
	_, err = g.ResolveRef(ctx, "refs/tags/"+in.Tag)
	exists := err == nil
	if err != nil && !errors.Is(err, git.ErrNotFound) {
		return nil, err
	}
	var sha string
	switch {
	case exists && !in.UseExisting:
		return nil, user.InvalidError("tag " + in.Tag + " already exists: tick \"use existing tag\" to release it")
	case !exists && in.UseExisting:
		return nil, user.InvalidError("tag " + in.Tag + " does not exist")
	case !exists:
		target := strings.TrimSpace(in.Target)
		if target == "" {
			target = rp.DefaultBranch
		}
		if sha, err = g.ResolveRef(ctx, target); err != nil {
			return nil, user.InvalidError("target " + target + " is not a branch, tag or commit of this repository")
		}
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var id int64
	err = tx.QueryRow(ctx, `INSERT INTO releases (repo_id, tag_name, title, body, draft, prerelease, author_id, published_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7, CASE WHEN $5 THEN NULL ELSE now() END) RETURNING id`,
		rp.ID, in.Tag, in.Title, in.Body, in.Draft, in.Prerelease, authorID).Scan(&id)
	if isUnique(err) {
		return nil, user.InvalidError("a release for tag " + in.Tag + " already exists")
	}
	if err != nil {
		return nil, err
	}
	if !exists {
		if err := g.UpdateRef(ctx, "refs/tags/"+in.Tag, sha, strings.Repeat("0", len(sha))); err != nil {
			slog.Warn("create tag", "repo", rp.ID, "tag", in.Tag, "err", err)
			return nil, user.InvalidError("could not create tag " + in.Tag + " (does it clash with another tag name?)")
		}
	}
	if err := tx.Commit(ctx); err != nil {
		if !exists {
			g.DeleteRef(ctx, "refs/tags/"+in.Tag, sha)
		}
		return nil, err
	}
	return s.Get(ctx, rp.ID, in.Tag)
}

// Update changes title, notes and the draft/prerelease flags; publishing a draft stamps published_at.
func (s *Store) Update(ctx context.Context, rel *Release, in Input) error {
	in.Tag = rel.Tag
	in, err := clean(in)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx, `UPDATE releases SET title=$2, body=$3, draft=$4, prerelease=$5,
		published_at = CASE WHEN $4 THEN published_at ELSE COALESCE(published_at, now()) END WHERE id=$1`,
		rel.ID, in.Title, in.Body, in.Draft, in.Prerelease)
	return err
}

// Delete removes the release and its asset files; the tag stays unless deleteTag.
func (s *Store) Delete(ctx context.Context, rp *repo.Repo, rel *Release, deleteTag bool) error {
	if _, err := s.DB.Exec(ctx, `DELETE FROM releases WHERE id=$1 AND repo_id=$2`, rel.ID, rp.ID); err != nil {
		return err
	}
	if err := os.RemoveAll(s.dir(rel.RepoID, rel.ID)); err != nil {
		slog.Warn("remove release assets", "release", rel.ID, "err", err)
	}
	if deleteTag {
		if err := s.Repos.Git(rp).DeleteRef(ctx, "refs/tags/"+rel.Tag, ""); err != nil {
			return fmt.Errorf("delete tag %s: %w", rel.Tag, err)
		}
	}
	return nil
}

const relCols = `r.id, r.repo_id, r.tag_name, r.title, r.body, r.draft, r.prerelease, r.author_id, u.username, r.created_at, r.published_at`
const relFrom = ` FROM releases r JOIN users u ON u.id=r.author_id `

func scanRel(row pgx.Row) (*Release, error) {
	r := &Release{}
	err := row.Scan(&r.ID, &r.RepoID, &r.Tag, &r.Title, &r.Body, &r.Draft, &r.Prerelease, &r.AuthorID, &r.Author, &r.CreatedAt, &r.PublishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

// Get returns the release of tag with its assets (drafts included: the caller hides them).
func (s *Store) Get(ctx context.Context, repoID int64, tag string) (*Release, error) {
	r, err := scanRel(s.DB.QueryRow(ctx, `SELECT `+relCols+relFrom+`WHERE r.repo_id=$1 AND r.tag_name=$2`, repoID, tag))
	if err != nil {
		return nil, err
	}
	return r, s.attach(ctx, []*Release{r})
}

// Latest is the newest published release that is neither draft nor prerelease.
func (s *Store) Latest(ctx context.Context, repoID int64) (*Release, error) {
	return scanRel(s.DB.QueryRow(ctx, `SELECT `+relCols+relFrom+`WHERE r.repo_id=$1 AND NOT r.draft AND NOT r.prerelease
		ORDER BY r.published_at DESC, r.id DESC LIMIT 1`, repoID))
}

type Result struct {
	Releases []*Release
	LatestID int64 // 0 = none
	Page     int
	HasNext  bool
}

// List pages releases newest first in a constant number of queries (releases, assets, latest).
func (s *Store) List(ctx context.Context, repoID int64, drafts bool, page int) (*Result, error) {
	page = max(page, 1)
	rows, err := s.DB.Query(ctx, `SELECT `+relCols+relFrom+`WHERE r.repo_id=$1 AND ($2 OR NOT r.draft)
		ORDER BY r.created_at DESC, r.id DESC LIMIT $3 OFFSET $4`, repoID, drafts, PerPage+1, (page-1)*PerPage)
	if err != nil {
		return nil, err
	}
	res := &Result{Page: page}
	for rows.Next() {
		r := &Release{}
		if err := rows.Scan(&r.ID, &r.RepoID, &r.Tag, &r.Title, &r.Body, &r.Draft, &r.Prerelease, &r.AuthorID, &r.Author, &r.CreatedAt, &r.PublishedAt); err != nil {
			rows.Close()
			return nil, err
		}
		res.Releases = append(res.Releases, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if res.HasNext = len(res.Releases) > PerPage; res.HasNext {
		res.Releases = res.Releases[:PerPage]
	}
	if err := s.attach(ctx, res.Releases); err != nil {
		return nil, err
	}
	if l, err := s.Latest(ctx, repoID); err == nil {
		res.LatestID = l.ID
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	return res, nil
}

// Tags is the set of tag names that have a release (drafts only if asked): one query for the tags page.
func (s *Store) Tags(ctx context.Context, repoID int64, drafts bool) (map[string]bool, error) {
	rows, err := s.DB.Query(ctx, `SELECT tag_name FROM releases WHERE repo_id=$1 AND ($2 OR NOT draft)`, repoID, drafts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out[t] = true
	}
	return out, rows.Err()
}

// attach loads the assets of rs in one query.
func (s *Store) attach(ctx context.Context, rs []*Release) error {
	if len(rs) == 0 {
		return nil
	}
	byID := map[int64]*Release{}
	ids := make([]int64, len(rs))
	for i, r := range rs {
		byID[r.ID], ids[i] = r, r.ID
	}
	rows, err := s.DB.Query(ctx, `SELECT id, release_id, name, size, content_type, sha256, download_count, created_at
		FROM release_assets WHERE release_id = ANY($1) ORDER BY name, id`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		a := &Asset{}
		if err := rows.Scan(&a.ID, &a.ReleaseID, &a.Name, &a.Size, &a.ContentType, &a.SHA256, &a.Downloads, &a.CreatedAt); err != nil {
			return err
		}
		byID[a.ReleaseID].Assets = append(byID[a.ReleaseID].Assets, a)
	}
	return rows.Err()
}

func (s *Store) dir(repoID, releaseID int64) string {
	return filepath.Join(s.Root, "releases", strconv.FormatInt(repoID, 10), strconv.FormatInt(releaseID, 10))
}

// SafeName reduces an uploaded file name to a plain base name: no directories, control characters or quotes.
func SafeName(name string) (string, error) {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '"' {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if len(name) > maxName {
		name = name[:maxName]
	}
	for !utf8.ValidString(name) {
		name = name[:len(name)-1]
	}
	if name == "" || name == "." || name == ".." {
		return "", user.InvalidError("invalid file name")
	}
	return name, nil
}

// AddAsset streams src to disk (hashing on the way, never into memory) and records it. Fails when src
// is larger than the cap or the release already has an asset of that name.
func (s *Store) AddAsset(ctx context.Context, rel *Release, uploaderID int64, name, ctype string, src io.Reader) (*Asset, error) {
	name, err := SafeName(name)
	if err != nil {
		return nil, err
	}
	if mt, _, err := mime.ParseMediaType(ctype); err != nil || strings.HasPrefix(mt, "multipart/") {
		ctype = "application/octet-stream"
	}
	limit := s.MaxAsset
	if limit <= 0 {
		limit = MaxAssetSize
	}
	dir := s.dir(rel.RepoID, rel.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, "upload-*")
	if err != nil {
		return nil, err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after the rename
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(src, limit+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	var mbe *http.MaxBytesError
	switch {
	case n > limit || errors.As(err, &mbe):
		return nil, user.InvalidError("file is larger than the " + strconv.FormatInt(limit, 10) + " byte limit")
	case err != nil:
		return nil, fmt.Errorf("store asset: %w", err)
	}
	a := &Asset{ReleaseID: rel.ID, Name: name, Size: n, ContentType: ctype, SHA256: hex.EncodeToString(h.Sum(nil))}
	err = s.DB.QueryRow(ctx, `INSERT INTO release_assets (release_id, name, size, content_type, sha256, uploader_id)
		VALUES ($1,$2,$3,$4,$5,$6) RETURNING id, created_at`, rel.ID, a.Name, a.Size, a.ContentType, a.SHA256, uploaderID).Scan(&a.ID, &a.CreatedAt)
	if isUnique(err) {
		return nil, user.InvalidError("this release already has a file named " + name)
	}
	if err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, filepath.Join(dir, strconv.FormatInt(a.ID, 10))); err != nil {
		s.DB.Exec(ctx, `DELETE FROM release_assets WHERE id=$1`, a.ID)
		return nil, err
	}
	return a, nil
}

// DeleteAsset removes one asset of a release of repoID (row first, then the file).
func (s *Store) DeleteAsset(ctx context.Context, repoID, assetID int64) error {
	var rid int64
	err := s.DB.QueryRow(ctx, `DELETE FROM release_assets a USING releases r WHERE a.id=$1 AND r.id=a.release_id AND r.repo_id=$2
		RETURNING r.id`, assetID, repoID).Scan(&rid)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	os.Remove(filepath.Join(s.dir(repoID, rid), strconv.FormatInt(assetID, 10)))
	return nil
}

// OpenAsset opens the named asset of rel; count adds one download.
func (s *Store) OpenAsset(ctx context.Context, rel *Release, name string, count bool) (*Asset, *os.File, error) {
	for _, a := range rel.Assets {
		if a.Name != name {
			continue
		}
		f, err := os.Open(filepath.Join(s.dir(rel.RepoID, rel.ID), strconv.FormatInt(a.ID, 10)))
		if err != nil {
			return nil, nil, err
		}
		if count {
			if _, err := s.DB.Exec(ctx, `UPDATE release_assets SET download_count = download_count+1 WHERE id=$1`, a.ID); err != nil {
				slog.Warn("count download", "asset", a.ID, "err", err)
			}
		}
		return a, f, nil
	}
	return nil, nil, ErrNotFound
}

// Newest is the most recently published non-draft release (prereleases included); ErrNotFound if none.
func (s *Store) Newest(ctx context.Context, repoID int64) (*Release, error) {
	return scanRel(s.DB.QueryRow(ctx, `SELECT `+relCols+relFrom+`WHERE r.repo_id=$1 AND NOT r.draft
		ORDER BY r.published_at DESC, r.id DESC LIMIT 1`, repoID))
}
