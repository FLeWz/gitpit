// Package web holds HTTP handlers, templates and static assets.
package web

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"gitpit/internal/auth"
	"gitpit/internal/ci"
	"gitpit/internal/codenav"
	"gitpit/internal/config"
	"gitpit/internal/githttp"
	"gitpit/internal/pages"
	"gitpit/internal/registry"
	"gitpit/internal/release"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

//go:embed templates static
var assets embed.FS

type Options struct {
	BaseURL string      // no trailing slash; https => Secure cookies
	Setup   *auth.Setup // nil when users already exist
	Secret  string      // reserved for later milestones (CI variable encryption)
	DataDir string      // GITPIT_DATA_DIR; bare repos live in DataDir/repos
	SSHHost string      // shown in SSH clone URLs
	SSHPort string

	ImportAllowPrivate bool // GITPIT_IMPORT_ALLOW_PRIVATE

	TrustedProxies []netip.Prefix // GITPIT_TRUSTED_PROXIES
	PagesDomain    string         // GITPIT_PAGES_DOMAIN ("" = Pages path mode only)
}

// Server is the root of the web app. Later milestones register routes on Mux
// (call their `s.xRoutes()` from NewServer) and render pages with Render, using a
// templates/<name>.html that defines "content" (parsed together with layout.html).
type Server struct {
	Pool  *pgxpool.Pool
	Mux   *http.ServeMux
	Opts  Options
	pages map[string]*template.Template
	limit *auth.Limiter // login / invite / reset / setup

	// Repos is the repo store. RepoMux serves /<owner>/<repo>/<rest>: register routes
	// relative to the repo ("GET /tree/{ref}/{path...}"); the handler gets the repo
	// via RepoFrom(r), already checked for Read access (see repo.go).
	Repos    *repo.Store
	Codenav  *codenav.Store // symbol index + code search; main runs its worker (Codenav.Run)
	Releases *release.Store
	Pages    *pages.Server    // serves published sites; outermost middleware (Handler)
	CI       *ci.Store        // set by main (needs the resolved secret); nil in tests that do not need CI
	Registry *registry.Server // /v2/ image registry; main runs Registry.Run and wires CI.Registry
	RepoMux  *http.ServeMux
	git      http.Handler // /<owner>/<repo>.git/...
}

// Page is the data every layout-based template receives.
type Page struct {
	Title, Error, Flash string
	Wide                bool      // full-width main (blob page)
	Rail                bool      // repositories rail (set by Render for repo pages; the dashboard sets it)
	RailData            *railData // filled by Render when Rail
	ErrPage             bool      // error pages render Error themselves (no flash banner)
	Active              string    // settings sidebar entry
	Data                any
	User                *user.User // filled by Render
	CSRF                string     // filled by Render
}

func NewServer(pool *pgxpool.Pool, o Options) *Server {
	s := &Server{Pool: pool, Mux: http.NewServeMux(), Opts: o, pages: map[string]*template.Template{},
		limit: auth.NewLimiter(1.0/3, 10), RepoMux: http.NewServeMux(),
		Repos: &repo.Store{DB: pool, Root: o.DataDir, ImportAllowPrivate: o.ImportAllowPrivate}}
	s.Codenav = codenav.NewStore(pool, s.Repos)
	s.Releases = &release.Store{DB: pool, Repos: s.Repos, Root: o.DataDir}
	s.Pages = pages.New(s.Repos, o.PagesDomain, o.BaseURL, o.TrustedProxies)
	gh, err := githttp.New(s.Repos)
	if err != nil {
		panic(err) // git is a hard runtime dependency
	}
	gh.Trusted, s.git = o.TrustedProxies, gh
	s.Registry = registry.New(s.Repos)
	s.Registry.Trusted = o.TrustedProxies
	s.Registry.JobToken = func(ctx context.Context, tok string) (int64, bool, error) {
		id, untrusted, err := ci.JobTokenInfo(ctx, pool, tok)
		if errors.Is(err, ci.ErrBadToken) {
			err = registry.ErrBadToken
		}
		return id, untrusted, err
	}
	s.Mux.Handle("/v2/", s.Registry) // docker clients cannot use cookies/CSRF: Basic auth inside the handler
	files, _ := fs.Glob(assets, "templates/*.html")
	for _, f := range files {
		if path.Base(f) == "layout.html" {
			continue
		}
		s.pages[strings.TrimSuffix(path.Base(f), ".html")] = template.Must(template.New("layout.html").Funcs(s.ciFuncs()).ParseFS(assets, "templates/layout.html", f))
	}
	s.Mux.HandleFunc("GET /healthz", s.healthz)
	s.Mux.Handle("GET /static/", http.FileServerFS(assets))
	// root-level icons; explicit routes beat the "/" owner catch-all
	for _, f := range []string{"favicon.ico", "favicon.svg", "apple-touch-icon.png"} {
		s.Mux.HandleFunc("GET /"+f, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "public, max-age=86400")
			http.ServeFileFS(w, r, assets, "static/"+f)
		})
	}
	s.authRoutes()
	s.sshKeyRoutes()
	s.repoRoutes()
	s.issueRoutes()
	s.mrRoutes()
	s.releaseRoutes()
	s.codenavRoutes()
	s.Mux.HandleFunc("GET /search", s.globalSearch)
	s.adminSettingsRoutes()
	s.pipelineRoutes()
	s.packageRoutes()
	s.pagesRoutes()
	return s
}

// Handler is the full stack: pages (own headers, no session) -> security headers -> session/CSRF -> mux.
func (s *Server) Handler() http.Handler {
	return s.Pages.Middleware(securityHeaders(s.releaseGate(auth.Middleware(s.Pool, s.secure())(s.Mux))))
}

func (s *Server) secure() bool { return strings.HasPrefix(s.Opts.BaseURL, "https://") }

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.Pool.Ping(ctx); err != nil {
		http.Error(w, "db unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte("ok\n"))
}

// Render executes template `name` inside the shared layout.
func (s *Server) Render(w http.ResponseWriter, r *http.Request, status int, name string, p Page) {
	p.User = auth.UserFrom(r.Context())
	p.Active = strings.TrimPrefix(name, "settings_")
	if sess := auth.SessionFrom(r.Context()); sess != nil {
		p.CSRF = sess.CSRF
	}
	if (p.Rail || RepoFrom(r) != nil) && !p.ErrPage {
		var err error
		if p.RailData, err = s.loadRail(r, RepoFrom(r)); err != nil {
			slog.Error("rail", "err", err) // the page still works without it
		}
		p.Rail = p.RailData != nil
	}
	var buf bytes.Buffer
	if err := s.pages[name].ExecuteTemplate(&buf, "layout", p); err != nil {
		slog.Error("render", "page", name, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	buf.WriteTo(w)
}

// Fail logs err and shows a friendly 500 page.
func (s *Server) Fail(w http.ResponseWriter, r *http.Request, err error) {
	slog.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	s.Render(w, r, http.StatusInternalServerError, "error", Page{ErrPage: true, Title: "Something went wrong", Error: "Something went wrong."})
}

func (s *Server) NotFound(w http.ResponseWriter, r *http.Request) {
	s.Render(w, r, http.StatusNotFound, "error", Page{ErrPage: true, Title: "Page not found", Error: "Not found."})
}

func (s *Server) Forbidden(w http.ResponseWriter, r *http.Request) {
	s.Render(w, r, http.StatusForbidden, "error", Page{ErrPage: true, Title: "Forbidden", Error: "You don't have access to this page."})
}

// RequireUser wraps a handler: anonymous -> redirect to /login.
func (s *Server) RequireUser(h func(http.ResponseWriter, *http.Request, *user.User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u := auth.UserFrom(r.Context())
		if u == nil {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		h(w, r, u)
	}
}

// RequireAdmin is RequireUser plus role admin (403 otherwise).
func (s *Server) RequireAdmin(h func(http.ResponseWriter, *http.Request, *user.User)) http.HandlerFunc {
	return s.RequireUser(func(w http.ResponseWriter, r *http.Request, u *user.User) {
		if !u.IsAdmin() {
			s.Forbidden(w, r)
			return
		}
		h(w, r, u)
	})
}

// ClientIP honours X-Forwarded-For / X-Real-IP only from Opts.TrustedProxies peers (see config.ClientIP).
func (s *Server) ClientIP(r *http.Request) string { return config.ClientIP(r, s.Opts.TrustedProxies) }

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}
