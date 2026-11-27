// Package githttp serves git smart HTTP at /<owner>/<repo>.git/... by running
// `git http-backend` as CGI behind PAT auth and repo.Can.
package githttp

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cgi"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"gitpit/internal/auth"
	"gitpit/internal/ci"
	"gitpit/internal/config"
	"gitpit/internal/repo"
	"gitpit/internal/settings"
	"gitpit/internal/user"
)

type Handler struct {
	store *repo.Store
	git   string // path to the git binary

	pwLimit *auth.Limiter // account-password attempts per client IP

	Trusted []netip.Prefix // trusted reverse proxies (config.ClientIP)
}

func New(store *repo.Store) (*Handler, error) {
	g, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("git not found: %w", err)
	}
	// Password tries are expensive (argon2) and guessable: bound them per client IP.
	return &Handler{store: store, git: g, pwLimit: auth.NewLimiter(0.5, 40)}, nil
}

// Smart-HTTP endpoints only; the dumb protocol (objects/*, HEAD) is not served.
var allowed = map[string]bool{"info/refs": true, "git-upload-pack": true, "git-receive-pack": true}

func (h *Handler) challenge(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="Gitpit", charset="UTF-8"`)
	http.Error(w, "authentication required", http.StatusUnauthorized)
}

// ServeHTTP expects r.URL.Path = /<owner>/<repo>.git/<endpoint>.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 3)
	if len(parts) != 3 || !strings.HasSuffix(parts[1], ".git") || !allowed[parts[2]] {
		http.NotFound(w, r)
		return
	}
	owner, name := parts[0], strings.TrimSuffix(parts[1], ".git")

	write := parts[2] == "git-receive-pack" || (parts[2] == "info/refs" && r.URL.Query().Get("service") == "git-receive-pack")
	action, scope := repo.Read, "repo:read"
	if write {
		action, scope = repo.Write, "repo:write"
	}

	// Basic auth: username + PAT, or username/email + account password (no 2FA exists).
	var u *user.User
	var jobRepo int64 // set when authenticated by a CI job token (fetch of its own repo only)
	if name, tok, ok := r.BasicAuth(); ok && name == "gitpit-ci-token" {
		var err error
		if jobRepo, err = ci.JobTokenRepo(r.Context(), h.store.DB, tok); errors.Is(err, ci.ErrBadToken) {
			h.challenge(w)
			return
		} else if err != nil {
			slog.Error("git job token", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if write {
			http.Error(w, "job tokens are read-only", http.StatusForbidden)
			return
		}
	} else if ok {
		var scopes []string
		var err error
		u, scopes, err = auth.AuthenticatePAT(r.Context(), h.store.DB, name, tok)
		if errors.Is(err, auth.ErrBadCredentials) {
			// Not a PAT: accept the account password (username or email) with full access.
			if !h.pwLimit.Allow(config.ClientIP(r, h.Trusted)) {
				http.Error(w, "too many authentication attempts", http.StatusTooManyRequests)
				return
			}
			u, err = auth.Login(r.Context(), h.store.DB, name, tok)
			scopes = []string{"repo:read", "repo:write"}
			if errors.Is(err, auth.ErrBadCredentials) {
				h.challenge(w)
				return
			}
		}
		if err != nil {
			slog.Error("git auth", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		// repo:write implies fetch.
		if !slices.Contains(scopes, scope) && !(scope == "repo:read" && slices.Contains(scopes, "repo:write")) {
			http.Error(w, "token lacks scope "+scope, http.StatusForbidden)
			return
		}
	}

	rp, err := h.store.Get(r.Context(), u, owner, name)
	if err != nil && !errors.Is(err, repo.ErrNotFound) {
		slog.Error("git repo lookup", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	var anonLimit int // > 0: unauthenticated push for an anonymous merge request (DESIGN §8.2)
	if u == nil && jobRepo == 0 && write && err == nil {
		anonLimit = h.anonPushLimit(r, rp)
	}
	switch {
	case err == nil && jobRepo != 0 && rp.ID == jobRepo:
	case err == nil && repo.Can(u, rp, action):
	case anonLimit > 0: // the hooks restrict the push to refs/for/<branch>
	case u == nil:
		h.challenge(w) // anonymous: don't reveal whether a private repo exists; anonymous push stays rejected
		return
	case err != nil || !repo.Can(u, rp, repo.Read):
		http.NotFound(w, r)
		return
	case rp.Archived:
		http.Error(w, "repository is archived (read-only)", http.StatusForbidden)
		return
	default:
		http.Error(w, "you do not have write access to this repository", http.StatusForbidden)
		return
	}

	env := []string{
		"GIT_HTTP_EXPORT_ALL=1",
		"GIT_PROJECT_ROOT=" + h.store.Dir(rp), // PATH_INFO is just the endpoint, so nothing user-controlled is joined
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GITPIT_REPO_ID=" + strconv.FormatInt(rp.ID, 10),
		"GITPIT_VIA=http",
		"GITPIT_USER_ID=", "GITPIT_USERNAME=",
	}
	if u != nil {
		// REMOTE_USER also enables receive-pack in http-backend.
		env = append(env, "REMOTE_USER="+u.Username, "GITPIT_USER_ID="+strconv.FormatInt(u.ID, 10), "GITPIT_USERNAME="+u.Username)
	}
	limit := int64(maxPush)
	if anonLimit > 0 {
		limit = int64(anonLimit)
		env = append(env, "REMOTE_USER=anonymous", "GITPIT_ANON=1", "GITPIT_CLIENT_IP="+config.ClientIP(r, h.Trusted))
		if r.ContentLength > limit || r.Header.Get("Content-Encoding") != "" {
			http.Error(w, fmt.Sprintf("push rejected: anonymous merge requests are limited to %d bytes", limit), http.StatusRequestEntityTooLarge)
			return
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, limit) // a lying Content-Length cannot exceed the limit either
		}
	}
	if r.ContentLength < 0 && r.Body != nil && r.Body != http.NoBody {
		// git sends big pushes chunked; http-backend answers 400 without CONTENT_LENGTH, so spool to disk.
		f, err := h.spool(w, r, limit)
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				http.Error(w, fmt.Sprintf("push rejected: larger than the %d byte limit", limit), http.StatusRequestEntityTooLarge)
				return
			}
			slog.Error("spool push body", "err", err)
			http.Error(w, "could not read request body", http.StatusBadRequest)
			return
		}
		defer f.Close() // already unlinked
		r.Body = f
	}
	if anonLimit > 0 && parts[2] == "git-receive-pack" && r.Body != nil {
		// git only sends credentials after a 401, so a logged-in pusher arrives anonymously: ask again unless it is a refs/for push.
		br := bufio.NewReader(r.Body)
		if anonNeedsAuth(br) {
			h.challenge(w)
			return
		}
		r.Body = struct {
			io.Reader
			io.Closer
		}{br, r.Body}
	}
	(&cgi.Handler{
		Path:       h.git,
		Args:       []string{"http-backend"},
		Root:       "/" + parts[0] + "/" + parts[1],
		Env:        env,
		InheritEnv: []string{"GITPIT_DATABASE_URL", "GITPIT_BASE_URL", "GITPIT_BIN", "HOME"},
		Stderr:     slogWriter{},
	}).ServeHTTP(w, r)
}

type slogWriter struct{}

func (slogWriter) Write(p []byte) (int, error) {
	slog.Warn("git http-backend", "stderr", strings.TrimSpace(string(p)))
	return len(p), nil
}

// maxPush bounds one authenticated request body (anonymous ones use the anon_mr_max_push_bytes setting).
const maxPush = 1 << 30

// spool copies the body to an unlinked temp file under DataDir/tmp and fixes r.ContentLength.
func (h *Handler) spool(w http.ResponseWriter, r *http.Request, limit int64) (*os.File, error) {
	dir := filepath.Join(h.store.Root, "tmp")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, "push-*")
	if err != nil {
		return nil, err
	}
	os.Remove(f.Name())
	n, err := io.Copy(f, http.MaxBytesReader(w, r.Body, limit))
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	r.ContentLength, r.TransferEncoding = n, nil
	return f, nil
}

// anonPushLimit returns the byte limit when an unauthenticated receive-pack is allowed for rp, else 0:
// both switches on, repo public with MRs enabled, not archived.
func (h *Handler) anonPushLimit(r *http.Request, rp *repo.Repo) int {
	if !rp.AnonymousMergeRequests || !rp.Public() || !rp.MergeRequestsEnabled || rp.Archived || rp.Importing() {
		return 0
	}
	set, err := settings.Get(r.Context(), h.store.DB)
	if err != nil || !set.AllowAnonymousMRs {
		return 0
	}
	return set.AnonMaxPushBytes
}

// anonNeedsAuth peeks at the receive-pack command pkt-lines: true if any ref is not refs/for/*.
// shortcut: looks at the first 4 KB only; later commands are still stopped by the pre-receive hook.
func anonNeedsAuth(br *bufio.Reader) bool {
	buf, _ := br.Peek(4096)
	for len(buf) >= 4 {
		n, err := strconv.ParseUint(string(buf[:4]), 16, 32)
		if err != nil || n < 4 || int(n) > len(buf) {
			return false
		}
		f := strings.Fields(strings.SplitN(string(buf[4:n]), "\x00", 2)[0])
		if len(f) == 3 && !strings.HasPrefix(f[2], "refs/for/") {
			return true
		}
		buf = buf[n:]
	}
	return false
}
