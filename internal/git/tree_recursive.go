package git

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// TreeFile is one blob of a recursive tree listing.
type TreeFile struct {
	Mode, SHA, Path string
	Size            int64
}

// lowPrio builds a git command run under `nice` when available (background indexing).
func (r Repo) lowPrio(ctx context.Context, args ...string) *exec.Cmd {
	args = append([]string{"-c", "core.quotepath=false", "--no-pager"}, args...)
	var cmd *exec.Cmd
	if n, err := exec.LookPath("nice"); err == nil {
		cmd = exec.CommandContext(ctx, n, append([]string{"-n", "10", "git"}, args...)...)
	} else {
		cmd = exec.CommandContext(ctx, "git", args...)
	}
	cmd.Dir = r.Dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0")
	return cmd
}

// WalkBlobs streams every blob (symlinks and submodules excluded) of ref, one callback per file.
func (r Repo) WalkBlobs(ctx context.Context, ref string, fn func(TreeFile) error) error {
	if err := ValidRef(ref); err != nil {
		return err
	}
	cmd := r.lowPrio(ctx, "ls-tree", "-r", "-z", "-l", "--end-of-options", ref)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	br := bufio.NewReader(out)
	var ferr error
	for ferr == nil {
		rec, err := br.ReadString(0)
		if err != nil {
			break
		}
		meta, name, ok := strings.Cut(strings.TrimSuffix(rec, "\x00"), "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 4 || f[1] != "blob" || f[0] == "120000" {
			continue
		}
		size, _ := strconv.ParseInt(f[3], 10, 64)
		ferr = fn(TreeFile{Mode: f[0], SHA: f[2], Path: name, Size: size})
	}
	if ferr != nil {
		io.Copy(io.Discard, out)
	}
	if werr := cmd.Wait(); ferr == nil && werr != nil {
		return fmt.Errorf("git ls-tree: %w", werr)
	}
	return ferr
}

// CatBatch reads blobs through one long-lived `git cat-file --batch` process.
type CatBatch struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

func (r Repo) StartCatBatch(ctx context.Context) (*CatBatch, error) {
	cmd := r.lowPrio(ctx, "cat-file", "--batch")
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &CatBatch{cmd, in, bufio.NewReader(out)}, nil
}

// Blob returns the content of a blob of at most max bytes (ErrNotFound if missing or larger).
func (c *CatBatch) Blob(sha string, max int64) ([]byte, error) {
	if !shaOK(sha) {
		return nil, ErrInvalid
	}
	if _, err := fmt.Fprintln(c.in, sha); err != nil {
		return nil, err
	}
	hdr, err := c.out.ReadString('\n')
	if err != nil {
		return nil, err
	}
	f := strings.Fields(hdr)
	if len(f) != 3 {
		return nil, ErrNotFound
	}
	size, _ := strconv.ParseInt(f[2], 10, 64)
	if size > max { // must still drain the object to stay in sync
		_, err = io.CopyN(io.Discard, c.out, size+1)
		if err != nil {
			return nil, err
		}
		return nil, ErrNotFound
	}
	buf := make([]byte, size+1)
	if _, err := io.ReadFull(c.out, buf); err != nil {
		return nil, err
	}
	return buf[:size], nil
}

func (c *CatBatch) Close() error { c.in.Close(); return c.cmd.Wait() }

func shaOK(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
