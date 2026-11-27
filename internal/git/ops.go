package git

import (
	"bufio"
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"
)

// --- last commit per path -------------------------------------------------

type lruKey struct{ dir, sha, sub string }
type lru struct {
	mu sync.Mutex
	ll *list.List
	m  map[lruKey]*list.Element
}
type lruEnt struct {
	k lruKey
	v map[string]Commit
}

const lruMax = 256

var lastCache = &lru{ll: list.New(), m: map[lruKey]*list.Element{}}

func (c *lru) get(k lruKey) (map[string]Commit, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[k]; ok {
		c.ll.MoveToFront(e)
		return e.Value.(*lruEnt).v, true
	}
	return nil, false
}

func (c *lru) put(k lruKey, v map[string]Commit) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[k] = c.ll.PushFront(&lruEnt{k, v})
	for c.ll.Len() > lruMax {
		e := c.ll.Back()
		c.ll.Remove(e)
		delete(c.m, e.Value.(*lruEnt).k)
	}
}

// LastCommitForPaths maps each entry name in dir to the last commit touching
// it. One streamed `git log --name-only`, stopped as soon as all are found.
// Cached by (repo dir, commit SHA, dir): commits are immutable.
func (r Repo) LastCommitForPaths(ctx context.Context, ref, dir string) (map[string]Commit, error) {
	sha, err := r.ResolveRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	dir, err = cleanPath(dir)
	if err != nil {
		return nil, err
	}
	key := lruKey{r.Dir, sha, dir}
	if v, ok := lastCache.get(key); ok {
		return v, nil
	}
	es, err := r.ListTree(ctx, sha, dir)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, e := range es {
		want[e.Name] = true
	}
	res := map[string]Commit{}
	args := []string{"log", "-z", "--name-only", "--format=%x01%H%x1f%P%x1f%an%x1f%ae%x1f%aI%x1f%s", "--end-of-options", sha}
	if dir != "" {
		args = append(args, "--", dir+"/")
	}
	p, err := r.start(ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	defer p.Close()
	br := bufio.NewReader(p)
	var cur Commit
	for len(res) < len(want) {
		tok, rerr := br.ReadString(0)
		tok = strings.TrimSuffix(tok, "\x00")
		if h, ok := strings.CutPrefix(tok, "\x01"); ok {
			f := strings.SplitN(h, "\x1f", 6)
			if len(f) == 6 {
				cur = Commit{SHA: f[0], Parents: strings.Fields(f[1]), Author: f[2], Email: f[3], Message: f[5]}
				cur.Date, _ = time.Parse(time.RFC3339, f[4])
			}
		} else if name := strings.TrimLeft(tok, "\n"); name != "" {
			rel := name
			if dir != "" {
				rel = strings.TrimPrefix(name, dir+"/")
			}
			first, _, _ := strings.Cut(rel, "/")
			if _, done := res[first]; !done && want[first] {
				res[first] = cur
			}
		}
		if rerr != nil {
			break
		}
	}
	// A cancelled/truncated read must not poison the cache.
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	lastCache.put(key, res)
	return res, nil
}

// --- blame ----------------------------------------------------------------

type BlameLine struct {
	Line    int
	SHA     string
	Author  string
	Time    time.Time
	Summary string
	Text    string
}

func (r Repo) Blame(ctx context.Context, ref, file string) ([]BlameLine, error) {
	if err := ValidRef(ref); err != nil {
		return nil, err
	}
	file, err := cleanPath(file)
	if err != nil || file == "" {
		return nil, fmt.Errorf("%w: path", ErrInvalid)
	}
	p, err := r.start(ctx, nil, "blame", "--porcelain", ref, "--", file)
	if err != nil {
		return nil, err
	}
	meta := map[string]*BlameLine{}
	var out []BlameLine
	var cur *BlameLine
	var line int
	br := bufio.NewReaderSize(p, 64<<10)
	for {
		l, rerr := readLine(br, 1<<20)
		if len(l) > 0 && l[0] == '\t' {
			bl := *cur
			bl.Line, bl.Text = line, l[1:]
			out = append(out, bl)
		} else if f := strings.Fields(l); len(f) >= 3 && len(f[0]) == 40 {
			line, _ = strconv.Atoi(f[2])
			if meta[f[0]] == nil {
				meta[f[0]] = &BlameLine{SHA: f[0]}
			}
			cur = meta[f[0]]
		} else if cur != nil {
			k, v, _ := strings.Cut(l, " ")
			switch k {
			case "author":
				cur.Author = v
			case "author-time":
				t, _ := strconv.ParseInt(v, 10, 64)
				cur.Time = time.Unix(t, 0).UTC()
			case "summary":
				cur.Summary = v
			}
		}
		if rerr != nil {
			break
		}
	}
	if err := p.Close(); err != nil {
		return nil, ErrNotFound
	}
	return out, nil
}

// readLine reads one line (without \n), truncating at max bytes and
// discarding the rest. Returns io.EOF with the final partial line, if any.
func readLine(br *bufio.Reader, max int) (string, error) {
	var sb strings.Builder
	for {
		frag, isPrefix, err := br.ReadLine()
		if sb.Len() < max {
			sb.Write(frag[:min(len(frag), max-sb.Len())])
		}
		if err != nil || !isPrefix {
			return sb.String(), err
		}
	}
}

// --- merge ----------------------------------------------------------------

// MergeTree merges theirs into ours without touching refs or worktrees and
// returns the resulting tree SHA. On conflict, conflicts lists the paths.
func (r Repo) MergeTree(ctx context.Context, ours, theirs string) (tree string, conflicts []string, err error) {
	if err = errors.Join(ValidRef(ours), ValidRef(theirs)); err != nil {
		return
	}
	p, err := r.start(ctx, nil, "merge-tree", "--write-tree", "--name-only", "--no-messages", "--end-of-options", ours, theirs)
	if err != nil {
		return
	}
	b, _ := io.ReadAll(p)
	werr := p.Close()
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) == 0 || len(lines[0]) < 40 {
		return "", nil, fmt.Errorf("merge-tree: %w", werr)
	}
	tree = lines[0]
	if werr != nil { // exit 1 = conflicts
		conflicts = lines[1:]
		return tree, conflicts, nil
	}
	return tree, nil, nil
}

type Ident struct{ Name, Email string }

var ErrConflict = errors.New("git: merge conflict")

// Merge builds (but does not publish) the result commit of merging source into
// target with strategy "merge", "squash" or "rebase"; the caller does
// update-ref. For "rebase", source must be a branch/ref name (git replay needs a ref).
func (r Repo) Merge(ctx context.Context, strategy, target, source, msg string, who Ident) (string, error) {
	tree, conflicts, err := r.MergeTree(ctx, target, source)
	if err != nil {
		return "", err
	}
	if len(conflicts) > 0 {
		return "", fmt.Errorf("%w: %s", ErrConflict, strings.Join(conflicts, ", "))
	}
	tsha, err := r.ResolveRef(ctx, target)
	if err != nil {
		return "", err
	}
	ssha, err := r.ResolveRef(ctx, source)
	if err != nil {
		return "", err
	}
	var parents []string
	switch strategy {
	case "merge":
		parents = []string{tsha, ssha}
	case "squash":
		parents = []string{tsha}
	case "rebase":
		base, err := r.MergeBase(ctx, tsha, ssha)
		if err != nil {
			return "", err
		}
		b, err := r.run(ctx, "replay", "--onto", tsha, base+".."+source)
		if err != nil {
			return "", err
		}
		f := strings.Fields(string(b)) // "update <ref> <new> <old>"
		if len(f) < 3 || f[0] != "update" {
			return "", fmt.Errorf("replay: unexpected output %q", b)
		}
		return f[2], nil
	default:
		return "", fmt.Errorf("%w: strategy %q", ErrInvalid, strategy)
	}
	args := []string{"commit-tree", tree}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	args = append(args, "-m", msg)
	cmd, err := r.startEnv(ctx, who, args...)
	if err != nil {
		return "", err
	}
	b, _ := io.ReadAll(cmd)
	if err := cmd.Close(); err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func (r Repo) startEnv(ctx context.Context, who Ident, args ...string) (*proc, error) {
	p, err := r.startWith(ctx, []string{
		"GIT_AUTHOR_NAME=" + who.Name, "GIT_AUTHOR_EMAIL=" + who.Email,
		"GIT_COMMITTER_NAME=" + who.Name, "GIT_COMMITTER_EMAIL=" + who.Email,
	}, nil, args...)
	return p, err
}
