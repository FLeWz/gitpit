// Package registry is an OCI Distribution / Docker Registry HTTP API v2 server mounted at /v2/.
// Image `<host>/<owner>/<repo>[/<sub/path>]:<tag>` belongs to Gitpit repository owner/repo; all access
// decisions go through repo.Can (see actor.can). Blob bytes are content-addressed on disk and shared
// across repos; a repo may only read blobs it is linked to (registry_repo_blobs).
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gitpit/internal/auth"
	"gitpit/internal/config"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

const (
	maxBlob     = 20 << 30 // bytes per blob
	maxManifest = 4 << 20
	CIUser      = "gitpit-ci-token"
)

// ErrBadToken is returned by JobToken for an unknown or finished job token.
var ErrBadToken = errors.New("registry: bad job token")

type Server struct {
	Repos   *repo.Store
	Trusted []netip.Prefix // trusted reverse proxies (config.ClientIP)
	// JobToken resolves a running job's CI_JOB_TOKEN to its repo; untrusted = pipeline of an anonymous MR.
	// Set by the web package (the registry cannot import ci, ci imports the registry).
	JobToken func(ctx context.Context, token string) (repoID int64, untrusted bool, err error)

	pwLimit *auth.Limiter // account-password attempts per client IP, same pattern as githttp
}

func New(store *repo.Store) *Server {
	return &Server{Repos: store, pwLimit: auth.NewLimiter(0.5, 40)}
}

func (s *Server) dir(p ...string) string {
	return filepath.Join(append([]string{s.Repos.Root, "registry"}, p...)...)
}

// ---- errors ----

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]any{{"code": code, "message": msg}}})
}

func challenge(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="Gitpit registry"`)
	writeErr(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
}

func internal(w http.ResponseWriter, what string, err error) {
	slog.Error("registry "+what, "err", err)
	writeErr(w, http.StatusInternalServerError, "UNKNOWN", "internal error")
}

// ---- authentication ----

// actor is who sent the request: anonymous, a user (PAT scopes or password = both), or a CI job.
type actor struct {
	authed    bool
	u         *user.User
	scopes    []string
	jobRepo   int64 // CI job token: only this repo
	untrusted bool  // job of an anonymous-MR pipeline: never writes
}

// can is the registry's permission check. Users go through repo.Can only; a job token is the one
// special case (it is not a user): its own repo, writes only while trusted, not archived/importing.
func (a *actor) can(rp *repo.Repo, write bool) bool {
	if a.jobRepo != 0 {
		return rp.ID == a.jobRepo && (!write || (!a.untrusted && !rp.Archived && !rp.Importing()))
	}
	act, scope := repo.Read, "repo:read"
	if write {
		act, scope = repo.Write, "repo:write"
	}
	if a.u != nil && !slices.Contains(a.scopes, scope) && !(!write && slices.Contains(a.scopes, "repo:write")) {
		return false
	}
	return repo.Can(a.u, rp, act)
}

// authenticate reads Basic credentials. ok=false: a response was already written.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (*actor, bool) {
	a := &actor{}
	name, tok, has := r.BasicAuth()
	if !has {
		return a, true
	}
	ctx, db := r.Context(), s.Repos.DB
	a.authed = true
	if name == CIUser {
		id, untrusted, err := s.JobToken(ctx, tok)
		switch {
		case errors.Is(err, ErrBadToken):
			challenge(w)
			return nil, false
		case err != nil:
			internal(w, "job token", err)
			return nil, false
		}
		a.jobRepo, a.untrusted = id, untrusted
		return a, true
	}
	u, scopes, err := auth.AuthenticatePAT(ctx, db, name, tok)
	if errors.Is(err, auth.ErrBadCredentials) {
		ip := config.ClientIP(r, s.Trusted)
		if !s.pwLimit.Allow(ip) {
			writeErr(w, http.StatusTooManyRequests, "TOOMANYREQUESTS", "too many authentication attempts")
			return nil, false
		}
		u, err = auth.Login(ctx, db, name, tok)
		if err == nil {
			s.pwLimit.Refund(ip) // docker sends the password with every request: only failures count
		}
		scopes = []string{"repo:read", "repo:write"} // account password = full access
		if errors.Is(err, auth.ErrBadCredentials) {
			challenge(w)
			return nil, false
		}
	}
	if err != nil {
		internal(w, "auth", err)
		return nil, false
	}
	a.u, a.scopes = u, scopes
	return a, true
}

// ---- names ----

var (
	compRe   = regexp.MustCompile(`^[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*$`)
	digestRe = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	tagRe    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
)

// ParseName splits a (lowercased) image name into Gitpit owner, repo and the optional image sub-path.
func ParseName(name string) (owner, rname, img string, ok bool) {
	name = strings.ToLower(name)
	parts := strings.Split(name, "/")
	if len(name) > 255 || len(parts) < 2 {
		return "", "", "", false
	}
	for _, p := range parts {
		if !compRe.MatchString(p) {
			return "", "", "", false
		}
	}
	return parts[0], parts[1], strings.Join(parts[2:], "/"), true
}

type apiErr struct {
	status    int
	code, msg string
}

func (e *apiErr) write(w http.ResponseWriter) {
	if e.status == http.StatusUnauthorized {
		challenge(w)
		return
	}
	writeErr(w, e.status, e.code, e.msg)
}

func unknown() *apiErr {
	return &apiErr{http.StatusNotFound, "NAME_UNKNOWN", "repository name not known to registry"}
}

// find resolves an image name to its repo and checks the actor's permission. Unknown and unreadable
// repos look the same to anonymous callers (401); authenticated ones get 404 like the rest of Gitpit.
func (s *Server) find(ctx context.Context, a *actor, name string, write bool) (*repo.Repo, string, *apiErr) {
	owner, rname, img, valid := ParseName(name)
	if !valid {
		return nil, "", &apiErr{http.StatusBadRequest, "NAME_INVALID", "invalid repository name"}
	}
	rp, err := s.Repos.Get(ctx, a.u, owner, rname)
	if err != nil && !errors.Is(err, repo.ErrNotFound) {
		slog.Error("registry repo lookup", "err", err)
		return nil, "", &apiErr{http.StatusInternalServerError, "UNKNOWN", "internal error"}
	}
	switch {
	case err == nil && a.can(rp, write):
		return rp, img, nil
	case !a.authed:
		return nil, "", &apiErr{http.StatusUnauthorized, "UNAUTHORIZED", ""}
	case err != nil || !a.can(rp, false):
		return nil, "", unknown()
	}
	return nil, "", &apiErr{http.StatusForbidden, "DENIED", "you may not push to this repository (no write access, or it is archived)"}
}

// lookup is find that writes the error response.
func (s *Server) lookup(w http.ResponseWriter, r *http.Request, a *actor, name string, write bool) (*repo.Repo, string, bool) {
	rp, img, e := s.find(r.Context(), a, name, write)
	if e != nil {
		e.write(w)
		return nil, "", false
	}
	return rp, img, true
}

// ---- routing ----

var (
	reUpload   = regexp.MustCompile(`^(.+)/blobs/uploads/([0-9a-f-]*)$`)
	reBlob     = regexp.MustCompile(`^(.+)/blobs/([^/]+)$`)
	reManifest = regexp.MustCompile(`^(.+)/manifests/([^/]+)$`)
	reTags     = regexp.MustCompile(`^(.+)/tags/list$`)
)

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Docker-Distribution-API-Version", "registry/2.0")
	h.Set("Cache-Control", "no-store")
	a, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/v2/")
	m := r.Method
	get := m == http.MethodGet || m == http.MethodHead
	var g []string
	switch {
	case p == "":
		// Always challenge anonymous callers: docker only sends credentials (for push) once it has seen
		// a challenge here. Anonymous pulls of public repos still work afterwards.
		if !a.authed {
			challenge(w)
		} else if get {
			h.Set("Content-Type", "application/json")
			w.Write([]byte("{}"))
		} else {
			writeErr(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "method not allowed")
		}
	case p == "_catalog" && get:
		s.catalog(w, r, a)
	case matchRe(reUpload, p, &g):
		s.uploads(w, r, a, g[1], g[2])
	case matchRe(reBlob, p, &g):
		s.blob(w, r, a, g[1], g[2])
	case matchRe(reManifest, p, &g):
		s.manifest(w, r, a, g[1], g[2])
	case matchRe(reTags, p, &g) && get:
		s.tags(w, r, a, g[1])
	default:
		writeErr(w, http.StatusNotFound, "UNSUPPORTED", "unknown endpoint")
	}
}

func matchRe(re *regexp.Regexp, s string, out *[]string) bool {
	m := re.FindStringSubmatch(s)
	*out = m
	return m != nil
}

// ValidTag reports whether s is a valid image tag.
func ValidTag(s string) bool { return tagRe.MatchString(s) }
