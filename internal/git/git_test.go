package git

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

var ctx = context.Background()

func sh(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@x")
	b, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, b)
	}
	return strings.TrimSpace(string(b))
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fixture: 3 commits on main, feature branch, tag v1.
func fixture(t *testing.T) Repo {
	r := Repo{Dir: t.TempDir()}
	if err := r.Init(ctx, false, "main"); err != nil {
		t.Fatal(err)
	}
	write(t, r.Dir, "README.md", "# hi\n")
	write(t, r.Dir, "src/a.go", "package a\n")
	write(t, r.Dir, "bin.dat", "a\x00b")
	sh(t, r.Dir, "add", ".")
	sh(t, r.Dir, "commit", "-qm", "one")
	sh(t, r.Dir, "tag", "-a", "v1", "-m", "rel")
	write(t, r.Dir, "src/a.go", "package a\n\nfunc A() {}\n")
	sh(t, r.Dir, "add", ".")
	sh(t, r.Dir, "commit", "-qm", "two\n\nbody")
	write(t, r.Dir, "README.md", "# hello\n")
	sh(t, r.Dir, "add", ".")
	sh(t, r.Dir, "commit", "-qm", "three")
	return r
}

func TestValidation(t *testing.T) {
	r := fixture(t)
	for _, ref := range []string{"-x", "--output=/tmp/x", "a..b", "a\nb", "", "a b", "HEAD@{1}"} {
		if _, err := r.ResolveRef(ctx, ref); !errors.Is(err, ErrInvalid) {
			t.Errorf("ref %q: %v", ref, err)
		}
	}
	for _, p := range []string{"../etc", "a/../b", "a\x00b", "-x"} {
		if _, err := r.ListTree(ctx, "HEAD", p); !errors.Is(err, ErrInvalid) {
			t.Errorf("path %q: %v", p, err)
		}
	}
}

func TestBrowse(t *testing.T) {
	r := fixture(t)
	refs, err := r.Refs(ctx)
	if err != nil || len(refs) != 2 {
		t.Fatalf("%v %+v", err, refs)
	}
	head, _ := r.ResolveRef(ctx, "main")
	for _, x := range refs {
		if x.Date.IsZero() || (x.Kind == "branch" && x.SHA != head) || x.Kind == "tag" && x.SHA == head {
			t.Errorf("bad ref %+v", x)
		}
	}
	if _, err := r.ResolveRef(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
	es, err := r.ListTree(ctx, "main", "")
	if err != nil || len(es) != 3 || es[0].Name != "src" || es[0].Type != "tree" || es[1].Name != "README.md" && es[1].Name != "bin.dat" {
		t.Fatalf("%v %+v", err, es)
	}
	es, _ = r.ListTree(ctx, "main", "src/")
	if len(es) != 1 || es[0].Name != "a.go" || es[0].Size != 23 {
		t.Fatalf("%+v", es)
	}
	if _, err := r.ListTree(ctx, "main", "missing"); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
	rc, size, bin, err := r.Blob(ctx, "main", "src/a.go")
	if err != nil || bin || size != 23 {
		t.Fatal(err, bin, size)
	}
	b, _ := io.ReadAll(rc)
	if err := rc.Close(); err != nil || string(b) != "package a\n\nfunc A() {}\n" {
		t.Fatalf("%v %q", err, b)
	}
	rc, _, bin, _ = r.Blob(ctx, "main", "bin.dat")
	if !bin {
		t.Error("want binary")
	}
	rc.Close()
	if _, _, _, err := r.Blob(ctx, "main", "src"); !errors.Is(err, ErrNotFound) {
		t.Error("tree as blob:", err)
	}
	cs, err := r.Log(ctx, "main", "", 0, 10)
	if err != nil || len(cs) != 3 || cs[0].Subject() != "three" || len(cs[0].Parents) != 1 || cs[1].Message != "two\n\nbody" {
		t.Fatalf("%v %+v", err, cs)
	}
	if cs, _ = r.Log(ctx, "main", "", 1, 1); len(cs) != 1 || cs[0].Subject() != "two" {
		t.Errorf("skip/limit %+v", cs)
	}
	if cs, _ = r.Log(ctx, "main", "src/a.go", 0, 10); len(cs) != 2 {
		t.Errorf("path log %d", len(cs))
	}
	c, err := r.Commit(ctx, head)
	if err != nil || c.Author != "T" || c.Date.IsZero() {
		t.Fatalf("%v %+v", err, c)
	}
	if n, _ := r.CountCommits(ctx, "main"); n != 3 {
		t.Error(n)
	}
	if p, err := r.ReadmeFinder(ctx, "main", ""); err != nil || p != "README.md" {
		t.Error(p, err)
	}
	if _, err := r.ReadmeFinder(ctx, "main", "src"); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
}

func TestBare(t *testing.T) {
	r := Repo{Dir: filepath.Join(t.TempDir(), "x.git")}
	if err := r.Init(ctx, true, "trunk"); err != nil {
		t.Fatal(err)
	}
	if out := sh(t, r.Dir, "symbolic-ref", "HEAD"); out != "refs/heads/trunk" {
		t.Error(out)
	}
}

func TestDiff(t *testing.T) {
	r := fixture(t)
	fs, err := r.CommitDiff(ctx, "main~1")
	if err != nil || len(fs) != 1 {
		t.Fatalf("%v %+v", err, fs)
	}
	f := fs[0]
	if f.NewPath != "src/a.go" || f.Additions != 2 || f.Deletions != 0 || len(f.Hunks) != 1 || f.Hunks[0].NewStart != 1 {
		t.Fatalf("%+v", f)
	}
	if l := f.Hunks[0].Lines; l[0].Kind != ' ' || l[0].Old != 1 || l[1].Kind != '+' || l[1].New != 2 {
		t.Fatalf("%+v", l)
	}
	fs, _ = r.CommitDiff(ctx, "main~2") // root commit
	if len(fs) != 3 || fs[0].Status != "added" {
		t.Fatalf("%+v", fs)
	}
	var bin bool
	for _, f := range fs {
		bin = bin || (f.Binary && f.NewPath == "bin.dat")
	}
	if !bin {
		t.Error("binary flag")
	}
	fs, _ = r.Diff(ctx, "v1", "main")
	if len(fs) != 2 {
		t.Fatalf("%+v", fs)
	}
}

func TestDiffRenameAndCap(t *testing.T) {
	r := Repo{Dir: t.TempDir()}
	r.Init(ctx, false, "main")
	write(t, r.Dir, "my file.txt", "x\ny\nz\nw\n")
	sh(t, r.Dir, "add", ".")
	sh(t, r.Dir, "commit", "-qm", "a")
	sh(t, r.Dir, "mv", "my file.txt", "new name.txt")
	write(t, r.Dir, "big.txt", strings.Repeat("l\n", 3500))
	sh(t, r.Dir, "add", ".")
	sh(t, r.Dir, "commit", "-qm", "b")
	fs, err := r.CommitDiff(ctx, "HEAD")
	if err != nil || len(fs) != 2 {
		t.Fatalf("%v %+v", err, fs)
	}
	for _, f := range fs {
		switch f.NewPath {
		case "new name.txt":
			if f.Status != "renamed" || f.OldPath != "my file.txt" {
				t.Errorf("%+v", f)
			}
		case "big.txt":
			if !f.Collapsed || f.Additions != 3500 || len(f.Hunks[0].Lines) != MaxDiffLines {
				t.Errorf("cap: %v %d %d", f.Collapsed, f.Additions, len(f.Hunks[0].Lines))
			}
		default:
			t.Errorf("unexpected %+v", f)
		}
	}
}

func TestLastCommitAndBlame(t *testing.T) {
	r := fixture(t)
	m, err := r.LastCommitForPaths(ctx, "main", "")
	if err != nil || len(m) != 3 {
		t.Fatalf("%v %+v", err, m)
	}
	if m["README.md"].Subject() != "three" || m["src"].Message != "two" || m["bin.dat"].Message != "one" {
		t.Fatalf("%+v", m)
	}
	if m2, _ := r.LastCommitForPaths(ctx, "main", ""); len(m2) != 3 { // cache hit
		t.Fatal("cache")
	}
	m, err = r.LastCommitForPaths(ctx, "main", "src")
	if err != nil || m["a.go"].Message != "two" {
		t.Fatalf("%v %+v", err, m)
	}
	bl, err := r.Blame(ctx, "main", "src/a.go")
	if err != nil || len(bl) != 3 || bl[0].Summary != "one" || bl[2].Summary != "two" || bl[2].Text != "func A() {}" || bl[2].Author != "T" || bl[2].Line != 3 {
		t.Fatalf("%v %+v", err, bl)
	}
}

func TestMerge(t *testing.T) {
	r := fixture(t)
	sh(t, r.Dir, "checkout", "-qb", "feat", "main~2")
	write(t, r.Dir, "f.txt", "f\n")
	sh(t, r.Dir, "add", ".")
	sh(t, r.Dir, "commit", "-qm", "feat1")
	sh(t, r.Dir, "checkout", "-q", "main")
	who := Ident{"M", "m@x"}
	mb, err := r.MergeBase(ctx, "main", "feat")
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := r.ResolveRef(ctx, "main~2"); mb != want {
		t.Error("merge base")
	}
	for strat, nparents := range map[string]int{"merge": 2, "squash": 1} {
		sha, err := r.Merge(ctx, strat, "main", "feat", "msg", who)
		if err != nil {
			t.Fatal(strat, err)
		}
		c, _ := r.Commit(ctx, sha)
		if len(c.Parents) != nparents || c.Author != "M" || c.Message != "msg" {
			t.Errorf("%s %+v", strat, c)
		}
		if out := sh(t, r.Dir, "ls-tree", "--name-only", sha); !strings.Contains(out, "f.txt") {
			t.Errorf("%s tree %s", strat, out)
		}
	}
	sha, err := r.Merge(ctx, "rebase", "main", "refs/heads/feat", "", who)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := r.Commit(ctx, sha)
	if c.Subject() != "feat1" || c.Parents[0] != sh(t, r.Dir, "rev-parse", "main") {
		t.Errorf("rebase %+v", c)
	}
	// conflict
	sh(t, r.Dir, "checkout", "-qb", "c1", "main~2")
	write(t, r.Dir, "README.md", "other\n")
	sh(t, r.Dir, "commit", "-qam", "c1")
	if _, err := r.Merge(ctx, "merge", "main", "c1", "m", who); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "README.md") {
		t.Errorf("conflict: %v", err)
	}
}
