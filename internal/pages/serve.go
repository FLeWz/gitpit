package pages

import (
	"container/list"
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"gitpit/internal/auth"
	"gitpit/internal/config"
	"gitpit/internal/git"
	"gitpit/internal/repo"
)

// MaxFile is the largest file served (413 above it).
const MaxFile = 100 << 20

// Server serves published repos. It is mounted as the OUTERMOST middleware (before sessions, CSRF and the
// app's security headers): pages requests never see or set a Gitpit cookie and never reach app routes.
type Server struct {
	Repos   *repo.Store
	Domain  string // GITPIT_PAGES_DOMAIN ("" = path mode only)
	BaseURL string // GITPIT_BASE_URL, used to show URLs
	Trusted []netip.Prefix

	lim   *auth.Limiter
	cache *lru
}

func New(repos *repo.Store, domain, baseURL string, trusted []netip.Prefix) *Server {
	return &Server{Repos: repos, Domain: domain, BaseURL: baseURL, Trusted: trusted,
		lim: auth.NewLimiter(50, 200), cache: newLRU(4096)} // generous per-IP bucket: a page view loads many assets
}

// URL is the public address shown in the UI: host mode when a domain is set, else path mode.
func (s *Server) URL(owner, name string) string {
	o := strings.ToLower(owner)
	if s.Domain != "" {
		if u, err := url.Parse(s.BaseURL); err == nil {
			return u.Scheme + "://" + o + "." + s.Domain + portOf(u) + "/" + url.PathEscape(name) + "/"
		}
	}
	return s.BaseURL + "/pages/" + url.PathEscape(o) + "/" + url.PathEscape(name) + "/"
}

func portOf(u *url.URL) string {
	if p := u.Port(); p != "" {
		return ":" + p
	}
	return ""
}

// Middleware routes pages hosts (any host under Domain) and /pages/... paths to the pages handler.
func (s *Server) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if owner, match := HostOwner(r.Host, s.Domain); match {
			segs := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)
			if owner == "" || segs[0] == "" {
				s.deny(w, true)
				return
			}
			rest := ""
			if len(segs) == 2 {
				rest = "/" + segs[1]
			}
			s.serve(w, r, owner, segs[0], rest, true)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/pages/") {
			segs := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/pages/"), "/", 3)
			if len(segs) < 2 || segs[0] == "" || segs[1] == "" {
				s.deny(w, false)
				return
			}
			rest := ""
			if len(segs) == 3 {
				rest = "/" + segs[2]
			}
			s.serve(w, r, segs[0], segs[1], rest, false)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// headers every pages response carries. Path mode shares the app's origin, so the document gets an opaque
// origin (sandbox without allow-same-origin): it cannot read the session cookie or act as the viewer.
func (s *Server) headers(w http.ResponseWriter, hostMode bool) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Resource-Policy", "cross-origin")
	h.Set("Access-Control-Allow-Origin", "*") // opaque-origin pages need CORS for fonts/fetch; content is public anyway
	if !hostMode {
		h.Set("Content-Security-Policy", "sandbox allow-scripts allow-forms allow-popups allow-modals allow-downloads")
	}
}

func (s *Server) deny(w http.ResponseWriter, hostMode bool) {
	s.headers(w, hostMode)
	plain(w, http.StatusNotFound, "404 not found\n")
}

func plain(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(code)
	io.WriteString(w, msg)
}

type site struct {
	repoID          int64
	owner, name     string
	branch, folder  string
	index, notFound string
}

// lookup reads the config on every request: disabling Pages (or the instance switch) is effective at once.
func (s *Server) lookup(ctx context.Context, owner, name string) (*site, error) {
	st := &site{}
	err := s.Repos.DB.QueryRow(ctx, `SELECT r.id, o.username, r.name, p.branch, p.folder, p.index_file, p.not_found_file
		FROM repos r JOIN users o ON o.id=r.owner_id JOIN repo_pages p ON p.repo_id=r.id
		WHERE lower(o.username)=lower($1) AND lower(r.name)=lower($2) AND p.enabled
		AND r.import_status NOT IN ('pending','running','failed')
		AND COALESCE((SELECT value='true' FROM settings WHERE key='pages_enabled'), false)`, owner, name).
		Scan(&st.repoID, &st.owner, &st.name, &st.branch, &st.folder, &st.index, &st.notFound)
	return st, err
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request, owner, name, rest string, hostMode bool) {
	s.headers(w, hostMode)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		plain(w, http.StatusMethodNotAllowed, "method not allowed\n")
		return
	}
	if !s.lim.Allow(config.ClientIP(r, s.Trusted)) {
		w.Header().Set("Retry-After", "5")
		plain(w, http.StatusTooManyRequests, "too many requests\n")
		return
	}
	rel, dir, ok := CleanPath(rest)
	if !ok {
		plain(w, http.StatusNotFound, "404 not found\n")
		return
	}
	st, err := s.lookup(r.Context(), owner, name)
	if err != nil {
		plain(w, http.StatusNotFound, "404 not found\n")
		return
	}
	g := s.Repos.Git(&repo.Repo{Owner: st.owner, Name: st.name})
	sha, err := g.ResolveRef(r.Context(), st.branch)
	if err != nil {
		plain(w, http.StatusNotFound, "404 not found\n")
		return
	}
	// look returns the entry at rel inside the published folder; rel=="" is the folder itself.
	look := func(rel string) (git.TreeEntry, bool) { return s.entry(r.Context(), g, st, sha, rel) }
	isFile := func(e git.TreeEntry, ok bool) bool { return ok && e.Type == "blob" && e.Mode != "120000" }

	var target string // path (relative to the folder) of the file to serve; "" = none
	e, found := look(rel)
	switch {
	case found && e.Type == "tree" && dir:
		if ie, ok := look(join("/", rel+"/"+st.index)); isFile(ie, ok) {
			target, e = join("/", rel+"/"+st.index), ie
		}
	case isFile(e, found) && !dir:
		target = rel
	case !dir && rel != "":
		if he, ok := look(rel + ".html"); isFile(he, ok) { // /about -> about.html (wins over a directory about/)
			target, e = rel+".html", he
		} else if found && e.Type == "tree" {
			loc := (&url.URL{Path: s.prefix(st, hostMode) + "/" + rel + "/", RawQuery: r.URL.RawQuery}).String()
			http.Redirect(w, r, loc, http.StatusMovedPermanently)
			return
		}
	case found && e.Type == "tree" && rel == "": // /repo without the trailing slash: relative links need it
		loc := (&url.URL{Path: s.prefix(st, hostMode) + "/", RawQuery: r.URL.RawQuery}).String()
		http.Redirect(w, r, loc, http.StatusMovedPermanently)
		return
	}
	status := http.StatusOK
	if target == "" {
		ne, ok := look(st.notFound)
		if st.notFound == "" || !isFile(ne, ok) {
			plain(w, http.StatusNotFound, "404 not found\n")
			return
		}
		target, e, status = st.notFound, ne, http.StatusNotFound
	}
	if e.Size > MaxFile {
		plain(w, http.StatusRequestEntityTooLarge, "file too large\n")
		return
	}
	date := s.commitDate(r.Context(), g, st.repoID, sha)
	h := w.Header()
	h.Set("Content-Type", ContentType(target))
	h.Set("Content-Length", strconv.FormatInt(e.Size, 10))
	if status == http.StatusOK {
		etag := `"` + e.SHA + `"`
		h.Set("ETag", etag)
		h.Set("Cache-Control", "public, max-age=60")
		if !date.IsZero() {
			h.Set("Last-Modified", date.UTC().Format(http.TimeFormat))
		}
		if etagMatch(r.Header.Get("If-None-Match"), etag) {
			h.Del("Content-Length")
			w.WriteHeader(http.StatusNotModified)
			return
		}
	} else {
		h.Set("Cache-Control", "no-cache")
	}
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	rc, _, _, err := g.Blob(r.Context(), sha, join(st.folder, target))
	if err != nil {
		return // headers are out; the connection just ends short
	}
	defer rc.Close()
	io.Copy(w, rc)
}

// prefix is the public URL prefix of the repo, without trailing slash.
func (s *Server) prefix(st *site, hostMode bool) string {
	if hostMode {
		return "/" + st.name
	}
	return "/pages/" + st.owner + "/" + st.name
}

func etagMatch(header, etag string) bool {
	for _, t := range strings.Split(header, ",") {
		if t = strings.TrimPrefix(strings.TrimSpace(t), "W/"); t == etag || t == "*" {
			return true
		}
	}
	return false
}

type cached struct {
	e    git.TreeEntry
	ok   bool
	date time.Time
}

// entry is the tree entry of rel inside the folder at commit sha. Entries are immutable per (repo, sha, path),
// so the cache never goes stale and needs no invalidation on push (a push just changes sha).
func (s *Server) entry(ctx context.Context, g git.Repo, st *site, sha, rel string) (git.TreeEntry, bool) {
	full := join(st.folder, rel)
	k := key{st.repoID, sha, full}
	if c, ok := s.cache.get(k); ok {
		return c.e, c.ok
	}
	var c cached
	if full == "" {
		c = cached{e: git.TreeEntry{Type: "tree", Mode: "040000"}, ok: true}
	} else if e, err := g.Entry(ctx, sha, full); err == nil {
		c = cached{e: e, ok: true}
	} else if !errors.Is(err, git.ErrNotFound) {
		return git.TreeEntry{}, false // transient failure (cancelled request ...): do not cache
	}
	s.cache.put(k, c)
	return c.e, c.ok
}

func (s *Server) commitDate(ctx context.Context, g git.Repo, id int64, sha string) time.Time {
	k := key{id, sha, "\x00commit"}
	if c, ok := s.cache.get(k); ok {
		return c.date
	}
	cm, err := g.Commit(ctx, sha)
	if err != nil {
		return time.Time{}
	}
	s.cache.put(k, cached{date: cm.Date})
	return cm.Date
}

type key struct {
	repo      int64
	sha, path string
}

// lru is a small mutex-guarded LRU: bounded memory, metadata only (never file bytes).
type lru struct {
	mu  sync.Mutex
	max int
	l   *list.List
	m   map[key]*list.Element
}

type lruItem struct {
	k key
	v cached
}

func newLRU(max int) *lru { return &lru{max: max, l: list.New(), m: map[key]*list.Element{}} }

func (c *lru) get(k key) (cached, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[k]; ok {
		c.l.MoveToFront(el)
		return el.Value.(*lruItem).v, true
	}
	return cached{}, false
}

func (c *lru) put(k key, v cached) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[k]; ok {
		el.Value.(*lruItem).v = v
		c.l.MoveToFront(el)
		return
	}
	c.m[k] = c.l.PushFront(&lruItem{k, v})
	for c.l.Len() > c.max {
		old := c.l.Back()
		c.l.Remove(old)
		delete(c.m, old.Value.(*lruItem).k)
	}
}
