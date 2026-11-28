package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gitpit/internal/db"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

func sh(t *testing.T, dir string, args ...string) {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@x")
	if b, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, b)
	}
}

func setup(t *testing.T) (*Store, *repo.Repo, *user.User) {
	ctx := context.Background()
	pool := db.TestPool(t)
	u, err := user.Create(ctx, pool, "alice", "a@x.org", "user", "x")
	if err != nil {
		t.Fatal(err)
	}
	rs := &repo.Store{DB: pool, Root: t.TempDir()}
	rp, err := rs.Create(ctx, u, "r", repo.CreateOpts{Visibility: "public", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	wd := t.TempDir()
	sh(t, wd, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(wd, "a.txt"), []byte("a"), 0o644)
	sh(t, wd, "add", ".")
	sh(t, wd, "commit", "-qm", "one")
	sh(t, wd, "tag", "v0.1")
	sh(t, wd, "push", "-q", rs.Dir(rp), "main", "v0.1")
	return &Store{DB: pool, Repos: rs, Root: t.TempDir()}, rp, u
}

func tagExists(t *testing.T, s *Store, rp *repo.Repo, tag string) bool {
	_, err := s.Repos.Git(rp).ResolveRef(context.Background(), "refs/tags/"+tag)
	return err == nil
}

func TestCreateNewAndExistingTag(t *testing.T) {
	ctx := context.Background()
	s, rp, u := setup(t)
	// new tag from the default branch
	r, err := s.Create(ctx, rp, u.ID, Input{Tag: "v1.0", Body: "notes"})
	if err != nil || r.Title != "v1.0" || r.PublishedAt == nil || !tagExists(t, s, rp, "v1.0") {
		t.Fatalf("new tag: %+v %v", r, err)
	}
	// same release twice: rejected, and a failed create leaves no tag behind
	if _, err := s.Create(ctx, rp, u.ID, Input{Tag: "v1.0", UseExisting: true}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("duplicate release: %v", err)
	}
	// existing tag needs the flag; the flag needs an existing tag
	if _, err := s.Create(ctx, rp, u.ID, Input{Tag: "v0.1"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("existing tag without flag: %v", err)
	}
	if _, err := s.Create(ctx, rp, u.ID, Input{Tag: "nope", UseExisting: true}); err == nil {
		t.Fatal("use-existing on a missing tag")
	}
	if tagExists(t, s, rp, "nope") {
		t.Fatal("tag created by failed release")
	}
	if _, err := s.Create(ctx, rp, u.ID, Input{Tag: "v0.1", UseExisting: true}); err != nil {
		t.Fatalf("existing tag: %v", err)
	}
	// target: branch ok, bogus not
	if _, err := s.Create(ctx, rp, u.ID, Input{Tag: "v2", Target: "main"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, rp, u.ID, Input{Tag: "v3", Target: "nope"}); err == nil || tagExists(t, s, rp, "v3") {
		t.Fatalf("bad target: %v", err)
	}
	for _, bad := range []string{"", "-x", "a..b", "refs/tags/x", "/x", "x/", "a//b", "x.lock", "a b", "x\ny", ".hidden", "a/.b", "x~1", "x{1}"} {
		if _, err := s.Create(ctx, rp, u.ID, Input{Tag: bad}); err == nil {
			t.Errorf("tag %q accepted", bad)
		}
	}
	// delete keeps the tag unless asked
	if err := s.Delete(ctx, rp, r, false); err != nil || !tagExists(t, s, rp, "v1.0") {
		t.Fatalf("delete keeps tag: %v", err)
	}
	r2, _ := s.Create(ctx, rp, u.ID, Input{Tag: "v1.0", UseExisting: true})
	if err := s.Delete(ctx, rp, r2, true); err != nil || tagExists(t, s, rp, "v1.0") {
		t.Fatalf("delete with tag: %v", err)
	}
}

func TestAssetStreamingAndCap(t *testing.T) {
	ctx := context.Background()
	s, rp, u := setup(t)
	r, _ := s.Create(ctx, rp, u.ID, Input{Tag: "v1"})
	data := bytes.Repeat([]byte("0123456789"), 10000)
	a, err := s.AddAsset(ctx, r, u.ID, "../../etc/pass\"wd\n", "text/plain; charset=utf-8", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if a.Size != int64(len(data)) || a.SHA256 != hex.EncodeToString(sum[:]) || a.Name != "passwd" {
		t.Fatalf("asset: %+v", a)
	}
	r, _ = s.Get(ctx, rp.ID, "v1")
	_, f, err := s.OpenAsset(ctx, r, "passwd", true)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	f.Close()
	if !bytes.Equal(got, data) {
		t.Fatal("content differs")
	}
	r, _ = s.Get(ctx, rp.ID, "v1")
	if r.Assets[0].Downloads != 1 {
		t.Fatalf("downloads %d", r.Assets[0].Downloads)
	}
	// duplicate name, and no stray temp file left
	if _, err := s.AddAsset(ctx, r, u.ID, "passwd", "", strings.NewReader("x")); err == nil {
		t.Fatal("duplicate asset name accepted")
	}
	ents, _ := os.ReadDir(s.dir(r.RepoID, r.ID))
	if len(ents) != 1 {
		t.Fatalf("files on disk: %d", len(ents))
	}
	// size cap
	s.MaxAsset = 100
	if _, err := s.AddAsset(ctx, r, u.ID, "big", "", bytes.NewReader(make([]byte, 101))); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Fatalf("cap: %v", err)
	}
	if _, err := s.AddAsset(ctx, r, u.ID, "ok", "", bytes.NewReader(make([]byte, 100))); err != nil {
		t.Fatalf("at cap: %v", err)
	}
	for _, bad := range []string{"", "..", ".", "a/", "\n"} {
		if _, err := s.AddAsset(ctx, r, u.ID, bad, "", strings.NewReader("x")); err == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
	// delete asset (other repo id cannot)
	if err := s.DeleteAsset(ctx, rp.ID+1, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign delete: %v", err)
	}
	if err := s.DeleteAsset(ctx, rp.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.dir(r.RepoID, r.ID), "1")); err == nil {
		t.Fatal("asset file remains")
	}
	// deleting the release removes the directory
	if err := s.Delete(ctx, rp, r, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.dir(r.RepoID, r.ID)); err == nil {
		t.Fatal("release dir remains")
	}
}

func TestDraftsLatestAndList(t *testing.T) {
	ctx := context.Background()
	s, rp, u := setup(t)
	mk := func(tag string, draft, pre bool) *Release {
		r, err := s.Create(ctx, rp, u.ID, Input{Tag: tag, Draft: draft, Prerelease: pre})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if _, err := s.Latest(ctx, rp.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("latest of nothing")
	}
	a := mk("v1", false, false)
	mk("v2-rc", false, true)
	d := mk("v3", true, false)
	if d.PublishedAt != nil {
		t.Fatal("draft has published_at")
	}
	if l, _ := s.Latest(ctx, rp.ID); l.ID != a.ID {
		t.Fatalf("latest %v", l)
	}
	if res, _ := s.List(ctx, rp.ID, false, 1); len(res.Releases) != 2 || res.LatestID != a.ID {
		t.Fatalf("public list: %+v", res)
	}
	if res, _ := s.List(ctx, rp.ID, true, 1); len(res.Releases) != 3 || res.Releases[0].Tag != "v3" {
		t.Fatalf("writer list: %+v", res)
	}
	if m, _ := s.Tags(ctx, rp.ID, false); len(m) != 2 || m["v3"] {
		t.Fatalf("tags: %v", m)
	}
	// publishing the draft makes it the latest
	if err := s.Update(ctx, d, Input{Title: "three", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	if l, _ := s.Latest(ctx, rp.ID); l.Tag != "v3" || l.Title != "three" || l.PublishedAt == nil {
		t.Fatalf("latest after publish: %+v", l)
	}
	// paging
	for i := 0; i < PerPage; i++ {
		mk("p"+string(rune('a'+i)), false, true)
	}
	res, _ := s.List(ctx, rp.ID, false, 1)
	res2, _ := s.List(ctx, rp.ID, false, 2)
	if len(res.Releases) != PerPage || !res.HasNext || len(res2.Releases) != 3 || res2.HasNext {
		t.Fatalf("paging: %d/%v %d/%v", len(res.Releases), res.HasNext, len(res2.Releases), res2.HasNext)
	}
}
