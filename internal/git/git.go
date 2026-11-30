// Package git wraps the git CLI for browsing. Arg slices only, never a shell;
// refs and paths are validated; blobs and logs are streamed.
package git

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	ErrNotFound = errors.New("git: not found")
	ErrInvalid  = errors.New("git: invalid ref or path")
)

// Repo is a git repository (bare or not) at Dir.
type Repo struct{ Dir string }

func hasCtl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// ValidRef rejects refs git could treat as options or revision syntax tricks.
func ValidRef(ref string) error {
	if ref == "" || ref[0] == '-' || strings.Contains(ref, "..") || hasCtl(ref) ||
		strings.ContainsAny(ref, " :?*[\\{") {
		return fmt.Errorf("%w: ref %q", ErrInvalid, ref)
	}
	return nil
}

// cleanPath validates a repo-relative path ("" = root) and strips slashes.
func cleanPath(p string) (string, error) {
	if hasCtl(p) || strings.HasPrefix(p, "-") {
		return "", fmt.Errorf("%w: path %q", ErrInvalid, p)
	}
	p = strings.Trim(p, "/")
	for _, c := range strings.Split(p, "/") {
		if c == ".." || (c == "" && p != "") {
			return "", fmt.Errorf("%w: path %q", ErrInvalid, p)
		}
	}
	return p, nil
}

type proc struct {
	io.Reader
	cmd    *exec.Cmd
	cancel context.CancelFunc
	stderr *bytes.Buffer
	eof    bool
}

func (p *proc) Read(b []byte) (int, error) {
	n, err := p.Reader.Read(b)
	if err == io.EOF {
		p.eof = true
	}
	return n, err
}

// Close kills the process if output wasn't fully read, then reaps it.
func (p *proc) Close() error {
	if !p.eof {
		p.cancel()
	}
	err := p.cmd.Wait()
	p.cancel()
	if !p.eof {
		return nil
	}
	return p.wrap(err)
}

func (p *proc) wrap(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("git %s: %w: %s", p.cmd.Args[1], err, strings.TrimSpace(p.stderr.String()))
}

func (r Repo) start(ctx context.Context, stdin io.Reader, args ...string) (*proc, error) {
	return r.startWith(ctx, nil, stdin, args...)
}

func (r Repo) startWith(ctx context.Context, env []string, stdin io.Reader, args ...string) (*proc, error) {
	ctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.quotepath=false", "--no-pager"}, args...)...)
	cmd.Dir = r.Dir
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0"), env...)
	cmd.Stdin = stdin
	p := &proc{cmd: cmd, cancel: cancel, stderr: &bytes.Buffer{}}
	cmd.Stderr = &limitBuf{b: p.stderr}
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	p.Reader = out
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	return p, nil
}

type limitBuf struct{ b *bytes.Buffer }

func (l *limitBuf) Write(p []byte) (int, error) {
	if l.b.Len() < 4096 {
		l.b.Write(p)
	}
	return len(p), nil
}

// run captures stdout; only for small, bounded outputs.
func (r Repo) run(ctx context.Context, args ...string) ([]byte, error) {
	p, err := r.start(ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	b, rerr := io.ReadAll(p)
	if cerr := p.Close(); cerr != nil {
		return b, cerr
	}
	return b, rerr
}

// Init creates a repository at r.Dir.
func (r Repo) Init(ctx context.Context, bare bool, defaultBranch string) error {
	if err := ValidRef(defaultBranch); err != nil {
		return err
	}
	if err := os.MkdirAll(r.Dir, 0o755); err != nil {
		return err
	}
	args := []string{"init", "--quiet", "--initial-branch=" + defaultBranch}
	if bare {
		args = append(args, "--bare")
	}
	_, err := r.run(ctx, args...)
	return err
}

type Ref struct {
	Name string // short name
	Kind string // "branch" or "tag"
	SHA  string // commit (tags peeled)
	Date time.Time
}

func (r Repo) Refs(ctx context.Context) ([]Ref, error) {
	b, err := r.run(ctx, "for-each-ref", "--format=%(refname)%00%(objectname)%00%(*objectname)%00%(creatordate:iso-strict)", "refs/heads", "refs/tags")
	if err != nil {
		return nil, err
	}
	var out []Ref
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		f := strings.Split(l, "\x00")
		if len(f) != 4 {
			continue
		}
		ref := Ref{SHA: f[1]}
		if f[2] != "" {
			ref.SHA = f[2]
		}
		ref.Date, _ = time.Parse(time.RFC3339, f[3])
		if n, ok := strings.CutPrefix(f[0], "refs/heads/"); ok {
			ref.Name, ref.Kind = n, "branch"
		} else {
			ref.Name, ref.Kind = strings.TrimPrefix(f[0], "refs/tags/"), "tag"
		}
		out = append(out, ref)
	}
	return out, nil
}

// ResolveRef returns the commit SHA for a branch, tag or SHA.
func (r Repo) ResolveRef(ctx context.Context, ref string) (string, error) {
	if err := ValidRef(ref); err != nil {
		return "", err
	}
	b, err := r.run(ctx, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", ErrNotFound
	}
	return strings.TrimSpace(string(b)), nil
}

type TreeEntry struct {
	Mode string
	Type string // blob, tree, commit
	SHA  string
	Name string
	Size int64 // 0 for trees/submodules
}

// ListTree lists entries of dir at ref, directories first.
func (r Repo) ListTree(ctx context.Context, ref, dir string) ([]TreeEntry, error) {
	if err := ValidRef(ref); err != nil {
		return nil, err
	}
	dir, err := cleanPath(dir)
	if err != nil {
		return nil, err
	}
	args := []string{"ls-tree", "-z", "-l", "--end-of-options", ref}
	if dir != "" {
		args = append(args, "--", dir+"/")
	}
	b, err := r.run(ctx, args...)
	if err != nil {
		return nil, ErrNotFound
	}
	var out []TreeEntry
	for _, rec := range bytes.Split(b, []byte{0}) {
		meta, name, ok := strings.Cut(string(rec), "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 4 {
			continue
		}
		e := TreeEntry{Mode: f[0], Type: f[1], SHA: f[2], Name: path.Base(name)}
		e.Size, _ = strconv.ParseInt(f[3], 10, 64)
		out = append(out, e)
	}
	if len(out) == 0 && dir != "" {
		return nil, ErrNotFound
	}
	sort.SliceStable(out, func(i, j int) bool {
		di, dj := out[i].Type == "tree", out[j].Type == "tree"
		if di != dj {
			return di
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// Entry returns the tree entry named exactly file at ref (ErrNotFound if none). Symlinks come back as mode
// 120000 and are never followed, so a link in the middle of file makes it "not found".
func (r Repo) Entry(ctx context.Context, ref, file string) (TreeEntry, error) {
	if err := ValidRef(ref); err != nil {
		return TreeEntry{}, err
	}
	file, err := cleanPath(file)
	if err != nil || file == "" {
		return TreeEntry{}, ErrNotFound
	}
	b, err := r.run(ctx, "ls-tree", "-z", "-l", "--end-of-options", ref, "--", file)
	if err != nil {
		return TreeEntry{}, ErrNotFound
	}
	for _, rec := range bytes.Split(b, []byte{0}) {
		meta, name, ok := strings.Cut(string(rec), "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 4 || name != file { // ls-tree matches by prefix/pattern; keep the exact name only
			continue
		}
		e := TreeEntry{Mode: f[0], Type: f[1], SHA: f[2], Name: path.Base(name)}
		e.Size, _ = strconv.ParseInt(f[3], 10, 64)
		return e, nil
	}
	return TreeEntry{}, ErrNotFound
}

type blobReader struct {
	io.Reader
	p *proc
}

func (b blobReader) Close() error { return b.p.Close() }

// Blob streams a file's content. Caller must Close. binary is true if the
// first 8000 bytes contain a NUL.
func (r Repo) Blob(ctx context.Context, ref, file string) (rc io.ReadCloser, size int64, binary bool, err error) {
	if err = ValidRef(ref); err != nil {
		return
	}
	if file, err = cleanPath(file); err != nil || file == "" {
		return nil, 0, false, fmt.Errorf("%w: empty path", ErrInvalid)
	}
	p, err := r.start(ctx, strings.NewReader(ref+":"+file+"\n"), "cat-file", "--batch")
	if err != nil {
		return
	}
	br := bufio.NewReaderSize(p, 32<<10)
	hdr, herr := br.ReadString('\n')
	f := strings.Fields(hdr)
	if herr != nil || len(f) != 3 || f[1] != "blob" {
		p.cancel()
		p.cmd.Wait()
		return nil, 0, false, ErrNotFound
	}
	size, _ = strconv.ParseInt(f[2], 10, 64)
	head, _ := br.Peek(int(min(size, 8000)))
	// eof flag lets Close report real errors after a full read.
	lr := &eofReader{Reader: io.LimitReader(br, size), p: p}
	return blobReader{lr, p}, size, bytes.IndexByte(head, 0) >= 0, nil
}

type eofReader struct {
	io.Reader
	p *proc
}

func (e *eofReader) Read(b []byte) (int, error) {
	n, err := e.Reader.Read(b)
	if err == io.EOF {
		e.p.eof = true
	}
	return n, err
}

type Commit struct {
	SHA     string
	Parents []string
	Author  string
	Email   string
	Date    time.Time
	Message string
}

func (c Commit) Subject() string { s, _, _ := strings.Cut(c.Message, "\n"); return s }

const commitFmt = "--format=%H%x1f%P%x1f%an%x1f%ae%x1f%aI%x1f%B"

func parseCommits(b []byte) []Commit {
	var out []Commit
	for _, rec := range bytes.Split(b, []byte{0}) {
		f := strings.SplitN(strings.TrimLeft(string(rec), "\n"), "\x1f", 6)
		if len(f) != 6 {
			continue
		}
		c := Commit{SHA: f[0], Parents: strings.Fields(f[1]), Author: f[2], Email: f[3], Message: strings.TrimSpace(f[5])}
		c.Date, _ = time.Parse(time.RFC3339, f[4])
		out = append(out, c)
	}
	return out
}

// Log returns up to limit commits reachable from ref touching file (optional).
func (r Repo) Log(ctx context.Context, ref, file string, skip, limit int) ([]Commit, error) {
	if err := ValidRef(ref); err != nil {
		return nil, err
	}
	file, err := cleanPath(file)
	if err != nil {
		return nil, err
	}
	args := []string{"log", "-z", commitFmt, "--skip=" + strconv.Itoa(max(skip, 0)), "-n", strconv.Itoa(max(limit, 1)), "--end-of-options", ref}
	if file != "" {
		args = append(args, "--", file)
	}
	b, err := r.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	return parseCommits(b), nil
}

func (r Repo) Commit(ctx context.Context, sha string) (Commit, error) {
	if err := ValidRef(sha); err != nil {
		return Commit{}, err
	}
	b, err := r.run(ctx, "log", "-1", "-z", commitFmt, "--end-of-options", sha)
	if err != nil {
		return Commit{}, ErrNotFound
	}
	cs := parseCommits(b)
	if len(cs) == 0 {
		return Commit{}, ErrNotFound
	}
	return cs[0], nil
}

func (r Repo) CountCommits(ctx context.Context, ref string) (int, error) {
	if err := ValidRef(ref); err != nil {
		return 0, err
	}
	b, err := r.run(ctx, "rev-list", "--count", "--end-of-options", ref)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(b)))
}

// MergeBase returns the best common ancestor, or ErrNotFound if unrelated.
func (r Repo) MergeBase(ctx context.Context, a, b string) (string, error) {
	if err := errors.Join(ValidRef(a), ValidRef(b)); err != nil {
		return "", err
	}
	out, err := r.run(ctx, "merge-base", "--end-of-options", a, b)
	if err != nil {
		return "", ErrNotFound
	}
	return strings.TrimSpace(string(out)), nil
}

var readmeNames = []string{"readme.md", "readme.markdown", "readme.rst", "readme.txt", "readme"}

// ReadmeFinder returns the path of the preferred README in dir at ref.
func (r Repo) ReadmeFinder(ctx context.Context, ref, dir string) (string, error) {
	es, err := r.ListTree(ctx, ref, dir)
	if err != nil {
		return "", err
	}
	for _, want := range readmeNames {
		for _, e := range es {
			if e.Type == "blob" && strings.ToLower(e.Name) == want {
				return path.Join(strings.Trim(dir, "/"), e.Name), nil
			}
		}
	}
	return "", ErrNotFound
}
