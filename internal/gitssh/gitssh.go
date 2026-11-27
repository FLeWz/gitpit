// Package gitssh is the built-in SSH server: public-key auth, and only
// `git-upload-pack` / `git-receive-pack` on repos the key's user may access.
package gitssh

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	gssh "github.com/gliderlabs/ssh"
	"golang.org/x/crypto/ssh"

	"gitpit/internal/auth"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

type Server struct {
	Store       *repo.Store
	MaxSessions int // concurrent git commands; 0 = 32
	sem         chan struct{}
}

const userKey = "gitpit-user"

// Same text for missing and invisible repos so private names don't leak.
const notFound = "repository not found"

var cmdRe = regexp.MustCompile(`^(git-upload-pack|git-receive-pack) '/?([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+?)(?:\.git)?/?'$`)

// ParseCommand strictly parses `git-upload-pack '<owner>/<repo>.git'`.
func ParseCommand(raw string) (verb, owner, name string, ok bool) {
	m := cmdRe.FindStringSubmatch(raw)
	if m == nil || m[2] == "." || m[2] == ".." || m[3] == "." || m[3] == ".." {
		return "", "", "", false
	}
	return m[1], m[2], m[3], true
}

// hostSigner loads or creates <dataDir>/ssh/host_ed25519 (0600).
func hostSigner(dataDir string) (ssh.Signer, error) {
	p := filepath.Join(dataDir, "ssh", "host_ed25519")
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		_, priv, _ := ed25519.GenerateKey(rand.Reader)
		blk, err := ssh.MarshalPrivateKey(priv, "gitpit")
		if err != nil {
			return nil, err
		}
		b = pem.EncodeToMemory(blk)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return ssh.ParsePrivateKey(b)
}

// ListenAndServe blocks until ctx is cancelled (then stops listening and closes sessions).
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return s.Serve(ctx, l)
}

func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	signer, err := hostSigner(s.Store.Root)
	if err != nil {
		l.Close()
		return fmt.Errorf("ssh host key: %w", err)
	}
	n := s.MaxSessions
	if n <= 0 {
		n = 32
	}
	s.sem = make(chan struct{}, n)
	srv := &gssh.Server{
		Handler:          s.handle,
		HostSigners:      []gssh.Signer{signer},
		PublicKeyHandler: s.auth,
		PtyCallback:      func(gssh.Context, gssh.Pty) bool { return false },
	}
	go func() { <-ctx.Done(); srv.Close() }()
	if err := srv.Serve(l); err != nil && !errors.Is(err, gssh.ErrServerClosed) {
		return err
	}
	return nil
}

func (s *Server) auth(ctx gssh.Context, key gssh.PublicKey) bool {
	u, err := auth.UserBySSHKey(ctx, s.Store.DB, key)
	if err != nil {
		if !errors.Is(err, auth.ErrUnknownKey) {
			slog.Error("ssh key lookup", "err", err)
		}
		return false
	}
	ctx.SetValue(userKey, u)
	return true
}

func fail(sess gssh.Session, msg string) {
	fmt.Fprintln(sess.Stderr(), msg)
	sess.Exit(1)
}

func (s *Server) handle(sess gssh.Session) {
	ctx := sess.Context()
	verb, owner, name, ok := ParseCommand(sess.RawCommand())
	if !ok {
		fail(sess, "only git-upload-pack and git-receive-pack are allowed")
		return
	}
	// Reload: the account may have been disabled since authentication.
	u, err := user.ByID(ctx, s.Store.DB, sess.Context().Value(userKey).(*user.User).ID)
	if err != nil || u.Disabled {
		fail(sess, "access denied")
		return
	}
	rp, err := s.Store.Get(ctx, u, owner, name)
	if err != nil && !errors.Is(err, repo.ErrNotFound) {
		slog.Error("ssh repo lookup", "err", err)
		fail(sess, "internal error")
		return
	}
	need := repo.Read
	if verb == "git-receive-pack" {
		need = repo.Write
	}
	switch {
	case err != nil || !repo.Can(u, rp, repo.Read):
		fail(sess, notFound)
		return
	case !repo.Can(u, rp, need):
		if rp.Archived {
			fail(sess, "repository is archived (read-only)")
		} else {
			fail(sess, "you do not have write access to this repository")
		}
		return
	}

	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	default:
		fail(sess, "server busy, try again later")
		return
	}
	if err := auth.TouchSSHKey(ctx, s.Store.DB, sess.PublicKey()); err != nil {
		slog.Warn("ssh last_used", "err", err)
	}

	cmd := exec.CommandContext(ctx, "git", strings.TrimPrefix(verb, "git-"), s.Store.Dir(rp))
	cmd.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GITPIT_REPO_ID=" + strconv.FormatInt(rp.ID, 10), "GITPIT_VIA=ssh",
		"GITPIT_USER_ID=" + strconv.FormatInt(u.ID, 10), "GITPIT_USERNAME=" + u.Username}
	for _, k := range []string{"PATH", "HOME", "GITPIT_DATABASE_URL", "GITPIT_BASE_URL", "GITPIT_BIN"} {
		if v := os.Getenv(k); v != "" {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	cmd.Stdout, cmd.Stderr = sess, sess.Stderr()
	in, err := cmd.StdinPipe()
	if err != nil {
		fail(sess, "internal error")
		return
	}
	// Not waited on: Wait must not block on a client that keeps stdin open after git exits.
	go func() { io.Copy(in, sess); in.Close() }()
	err = cmd.Run()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		slog.Error("ssh git exec", "err", err)
		code = 1
	}
	sess.Exit(code)
}
