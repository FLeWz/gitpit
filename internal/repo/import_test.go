package repo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitpit/internal/db"
	"gitpit/internal/user"
)

func TestParseImportURL(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://example.com/a/b.git": true, "http://example.com/a": true, "git://example.com/a.git": true,
		"file:///tmp/x": false, "/tmp/x": false, "ssh://git@example.com/a": false, "git@example.com:a/b.git": false,
		"ext::sh -c id": false, "ext::foo": false, "-oProxyCommand=x": false, "https://u:pw@example.com/a": false,
		"https:///nohost": false, "": false, "https://example.com/a b": false,
	} {
		_, err := ParseImportURL(raw)
		if (err == nil) != ok {
			t.Errorf("ParseImportURL(%q) err=%v want ok=%v", raw, err, ok)
		}
		if err != nil && raw != "" && strings.Contains(err.Error(), raw) {
			t.Errorf("error echoes input %q", raw)
		}
	}
}

// bareSource builds a bare repo with one commit on branch "trunk".
func bareSource(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	work, bare := filepath.Join(dir, "w"), filepath.Join(dir, "src.git")
	for _, args := range [][]string{{"init", "-q", "-b", "trunk", work},
		{"-C", work, "-c", "user.name=a", "-c", "user.email=a@x", "commit", "-q", "--allow-empty", "-m", "hi"},
		{"clone", "-q", "--bare", work, bare}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return bare
}

func waitStatus(t *testing.T, s *Store, o *user.User, name, want string) *Repo {
	t.Helper()
	for range 200 {
		r, err := s.Get(context.Background(), o, o.Username, name)
		if err != nil {
			t.Fatal(err)
		}
		if r.ImportStatus == want {
			return r
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s never reached %s", name, want)
	return nil
}

func TestImport(t *testing.T) {
	allowedSchemes["file"] = true
	t.Cleanup(func() { delete(allowedSchemes, "file") })
	pool := db.TestPool(t)
	s := &Store{DB: pool, Root: t.TempDir()}
	o, err := user.Create(context.Background(), pool, "alice", "a@x.org", "user", "h")
	if err != nil {
		t.Fatal(err)
	}
	src := bareSource(t)

	// success: default branch from remote HEAD, hooks installed, no remote URL kept, writes refused while pending
	r, err := s.StartImport(context.Background(), o, "ok", ImportOpts{URL: "file://" + src})
	if err != nil {
		t.Fatal(err)
	}
	if !r.Importing() || Can(o, r, Write) {
		t.Fatal("writes must be refused while importing")
	}
	r = waitStatus(t, s, o, "ok", "done")
	if r.DefaultBranch != "trunk" || Can(o, r, Write) == false {
		t.Fatalf("branch=%q", r.DefaultBranch)
	}
	if _, err := os.Stat(filepath.Join(s.Dir(r), "hooks", "post-receive")); err != nil {
		t.Fatal("hooks not installed")
	}
	if cfg, _ := os.ReadFile(filepath.Join(s.Dir(r), "config")); strings.Contains(string(cfg), src) {
		t.Fatal("remote url persisted in config")
	}

	// failure: bad source, secrets never in the stored error
	r, err = s.StartImport(context.Background(), o, "bad", ImportOpts{URL: "file://" + src + "-missing", Username: "bobuser", Token: "s3cr3tT0ken"})
	if err == nil {
		t.Fatal("token with file url must be rejected")
	}
	allowedSchemes["http"] = true
	r, err = s.StartImport(context.Background(), o, "bad", ImportOpts{URL: "http://127.0.0.1:1/nope.git", Username: "bobuser", Token: "s3cr3tT0ken"})
	if err != nil {
		t.Fatal(err)
	}
	r = waitStatus(t, s, o, "bad", "failed")
	if r.ImportError == "" || strings.Contains(r.ImportError, "s3cr3tT0ken") || strings.Contains(r.ImportError, "bobuser") {
		t.Fatalf("error=%q", r.ImportError)
	}
	if _, err := os.Stat(s.Dir(r)); err == nil {
		t.Fatal("partial dir left behind")
	}
	if _, err := s.StartImport(context.Background(), o, "x", ImportOpts{URL: "ssh://h/x"}); err == nil {
		t.Fatal("ssh must be rejected")
	}
	if _, err := s.StartImport(context.Background(), o, "ok", ImportOpts{URL: "file://" + src}); err != ErrExists {
		t.Fatalf("dup: %v", err)
	}

	// crash recovery
	pool.Exec(context.Background(), `UPDATE repos SET import_status='running' WHERE name='ok'`)
	if err := s.RecoverImports(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, s, o, "ok", "failed")
}

func TestImportConcurrencyBound(t *testing.T) {
	allowedSchemes["file"] = true
	t.Cleanup(func() { delete(allowedSchemes, "file"); importHook = nil })
	pool := db.TestPool(t)
	s := &Store{DB: pool, Root: t.TempDir()}
	o, _ := user.Create(context.Background(), pool, "alice", "a@x.org", "user", "h")
	src := bareSource(t)
	var cur, max atomic.Int32
	importHook = func() {
		n := cur.Add(1)
		for m := max.Load(); n > m && !max.CompareAndSwap(m, n); m = max.Load() {
		}
		time.Sleep(200 * time.Millisecond)
		cur.Add(-1)
	}
	names := []string{"c1", "c2", "c3", "c4", "c5", "c6"}
	for _, n := range names {
		if _, err := s.StartImport(context.Background(), o, n, ImportOpts{URL: "file://" + src}); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range names {
		waitStatus(t, s, o, n, "done")
	}
	if m := max.Load(); m != int32(importWorkers) {
		t.Fatalf("max concurrent imports = %d, want %d", m, importWorkers)
	}
}
