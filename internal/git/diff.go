package git

import (
	"bufio"
	"context"
	"io"
	"strconv"
	"strings"
)

const MaxDiffLines = 3000

type DiffLine struct {
	Kind     byte // ' ', '+', '-'
	Text     string
	Old, New int // line numbers; 0 if n/a
}

type Hunk struct {
	Header             string
	OldStart, OldLines int
	NewStart, NewLines int
	Lines              []DiffLine
}

type FileDiff struct {
	OldPath, NewPath string
	Status           string // added, deleted, modified, renamed
	Binary           bool
	Collapsed        bool // lines beyond MaxDiffLines were dropped
	Additions        int
	Deletions        int
	Hunks            []Hunk
}

// Diff compares two revisions (two-dot). Use MergeBase for MR-style diffs.
func (r Repo) Diff(ctx context.Context, a, b string) ([]FileDiff, error) {
	if err := ValidRef(a); err != nil {
		return nil, err
	}
	if err := ValidRef(b); err != nil {
		return nil, err
	}
	return r.diff(ctx, "diff", "-M", "--no-color", "--no-ext-diff", "--end-of-options", a, b)
}

// CommitDiff diffs a commit against its first parent (or the empty tree).
func (r Repo) CommitDiff(ctx context.Context, sha string) ([]FileDiff, error) {
	if err := ValidRef(sha); err != nil {
		return nil, err
	}
	return r.diff(ctx, "diff-tree", "-p", "-r", "-M", "--root", "-m", "--first-parent", "--no-color", "--no-ext-diff", "--no-commit-id", "--end-of-options", sha)
}

func (r Repo) diff(ctx context.Context, args ...string) ([]FileDiff, error) {
	p, err := r.start(ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	files, perr := parseDiff(p)
	if err := p.Close(); err != nil {
		return nil, err
	}
	return files, perr
}

func parseDiff(rd io.Reader) ([]FileDiff, error) {
	br := bufio.NewReaderSize(rd, 64<<10)
	var files []FileDiff
	var f *FileDiff
	var h *Hunk
	var stored, oldN, newN int
	for {
		l, err := readLine(br, 64<<10)
		switch {
		case strings.HasPrefix(l, "diff --git "):
			files = append(files, FileDiff{Status: "modified"})
			f, h = &files[len(files)-1], nil
			f.OldPath, f.NewPath = splitGitHeader(strings.TrimPrefix(l, "diff --git "))
			stored = 0
		case f == nil:
		case h != nil && (l == "" || l[0] == ' ' || l[0] == '+' || l[0] == '-' || l[0] == '\\'):
			if l != "" && l[0] == '\\' {
				break
			}
			kind := byte(' ')
			if l != "" {
				kind = l[0]
			}
			dl := DiffLine{Kind: kind}
			if kind != '+' {
				dl.Old, oldN = oldN, oldN+1
			}
			if kind != '-' {
				dl.New, newN = newN, newN+1
			}
			switch kind {
			case '+':
				f.Additions++
			case '-':
				f.Deletions++
			}
			if stored >= MaxDiffLines {
				f.Collapsed = true
			} else {
				if l != "" {
					dl.Text = l[1:]
				}
				h.Lines = append(h.Lines, dl)
				stored++
			}
		case strings.HasPrefix(l, "@@ "):
			f.Hunks = append(f.Hunks, Hunk{Header: l})
			h = &f.Hunks[len(f.Hunks)-1]
			h.OldStart, h.OldLines, h.NewStart, h.NewLines = parseHunkHeader(l)
			oldN, newN = h.OldStart, h.NewStart
		case h != nil:
		case strings.HasPrefix(l, "new file mode"):
			f.Status = "added"
		case strings.HasPrefix(l, "deleted file mode"):
			f.Status = "deleted"
		case strings.HasPrefix(l, "rename from "):
			f.Status, f.OldPath = "renamed", strings.TrimPrefix(l, "rename from ")
		case strings.HasPrefix(l, "rename to "):
			f.NewPath = strings.TrimPrefix(l, "rename to ")
		case strings.HasPrefix(l, "Binary files "), strings.HasPrefix(l, "GIT binary patch"):
			f.Binary = true
		}
		if err == io.EOF {
			return files, nil
		}
		if err != nil {
			return files, err
		}
	}
}

// splitGitHeader handles the common "a/X b/X" case; renames get overridden by
// "rename from/to" lines. shortcut: ambiguous header with spaces and a rename.
func splitGitHeader(s string) (string, string) {
	if n := len(s); n%2 == 1 {
		h := (n - 1) / 2
		if s[:h] != "" && s[h] == ' ' && s[2:h] == s[h+3:] {
			return s[2:h], s[h+3:]
		}
	}
	a, b, _ := strings.Cut(s, " b/")
	return strings.TrimPrefix(a, "a/"), b
}

func parseHunkHeader(l string) (os, ol, ns, nl int) {
	f := strings.Fields(l) // @@ -a,b +c,d @@ ...
	if len(f) < 3 {
		return
	}
	pair := func(s string) (int, int) {
		a, b, ok := strings.Cut(s[1:], ",")
		x, _ := strconv.Atoi(a)
		y := 1
		if ok {
			y, _ = strconv.Atoi(b)
		}
		return x, y
	}
	os, ol = pair(f[1])
	ns, nl = pair(f[2])
	return
}
