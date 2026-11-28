package web

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"gitpit/internal/auth"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

type repoKey struct{}

// RepoFrom returns the repo of a request served through RepoMux (never nil there).
func RepoFrom(r *http.Request) *repo.Repo {
	rp, _ := r.Context().Value(repoKey{}).(*repo.Repo)
	return rp
}

// repoRoutes mounts everything under /<owner>[/<repo>[/...]] on one catch-all, because
// net/http's mux can't express "/{owner}/{repo}/..." next to "/static/" without a conflict.
func (s *Server) repoRoutes() {
	s.Mux.HandleFunc("/", s.dispatch)
	s.browseRoutes() // browse.go: home, tree, blob, raw, blame, commits, commit, branches, tags, compare
	s.RepoMux.HandleFunc("GET /settings", s.RequireRepo(repo.Admin, s.settingsPage))
	s.RepoMux.HandleFunc("POST /settings", s.RequireRepo(repo.Admin, s.settingsSave))
	s.RepoMux.HandleFunc("POST /settings/archive", s.RequireRepo(repo.Admin, s.settingsArchive))
	s.RepoMux.HandleFunc("POST /settings/rename", s.RequireRepo(repo.Owner, s.settingsRename))
	s.RepoMux.HandleFunc("POST /settings/transfer", s.RequireRepo(repo.Owner, s.settingsTransfer))
	s.RepoMux.HandleFunc("POST /settings/delete", s.RequireRepo(repo.Owner, s.settingsDelete))
	s.RepoMux.HandleFunc("GET /settings/collaborators", s.RequireRepo(repo.Admin, s.collabPage))
	s.RepoMux.HandleFunc("POST /settings/collaborators", s.RequireRepo(repo.Admin, s.collabSet))
	s.RepoMux.HandleFunc("POST /settings/collaborators/{uid}/remove", s.RequireRepo(repo.Admin, s.collabRemove))
	s.branchProtectionRoutes()
	s.Mux.HandleFunc("GET /new", s.RequireUser(s.newRepoForm))
	s.Mux.HandleFunc("POST /new", s.RequireUser(s.newRepoSubmit))
}

// dispatch routes /<user>, /<owner>/<repo>.git/... (git HTTP) and /<owner>/<repo>/...
// (RepoMux, with the repo path prefix stripped and the repo in the context).
func (s *Server) dispatch(w http.ResponseWriter, r *http.Request) {
	segs := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 3)
	owner := segs[0]
	if owner == "" || user.IsReserved(owner) {
		s.NotFound(w, r)
		return
	}
	if len(segs) == 1 {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.profile(w, r, owner)
		return
	}
	if strings.HasSuffix(segs[1], ".git") {
		s.git.ServeHTTP(w, r)
		return
	}
	viewer := auth.UserFrom(r.Context())
	rp, err := s.Repos.Get(r.Context(), viewer, owner, segs[1])
	if errors.Is(err, repo.ErrNotFound) || (err == nil && !repo.Can(viewer, rp, repo.Read) && !(len(segs) == 3 && rp.Public() && anonPath.MatchString(segs[2]))) {
		s.NotFound(w, r) // same answer for "missing" and "private": don't leak existence
		return
	}
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	rest := "/"
	if len(segs) == 3 {
		rest += segs[2]
	}
	if rp.Importing() && !strings.HasPrefix(rest, "/settings") { // bare repo not usable yet
		s.Render(w, r, 200, "repo_import", Page{Title: rp.Name, Data: map[string]any{"Repo": rp}})
		return
	}
	rp.ViewerAdmin = repo.Can(viewer, rp, repo.Admin)
	rp.ActiveTab = activeTab(rest)
	if rp.ActiveTab == "settings" {
		rp.SettingsTab, _, _ = strings.Cut(strings.TrimPrefix(strings.TrimPrefix(rest, "/settings"), "/"), "/")
	}
	if err := s.Repos.LoadHeader(r.Context(), rp); err != nil {
		s.Fail(w, r, err)
		return
	}
	r2 := r.WithContext(context.WithValue(r.Context(), repoKey{}, rp))
	u := *r.URL
	u.Path, u.RawPath = rest, ""
	r2.URL = &u
	s.RepoMux.ServeHTTP(w, r2)
}

// RequireRepo gates a RepoMux handler on repo.Can(user, repo, action): anonymous -> login, else 403.
// Use it for every route that is more than a plain read.
func (s *Server) RequireRepo(a repo.Action, h func(http.ResponseWriter, *http.Request, *user.User, *repo.Repo)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rp := RepoFrom(r)
		u := auth.UserFrom(r.Context())
		switch {
		case repo.Can(u, rp, a):
			h(w, r, u, rp)
		case u == nil:
			http.Redirect(w, r, "/login", http.StatusSeeOther)
		default:
			s.Forbidden(w, r)
		}
	}
}

// activeTab maps a repo-relative path to the repotabs entry to highlight.
func activeTab(rest string) string {
	first, _, _ := strings.Cut(strings.TrimPrefix(rest, "/"), "/")
	switch first {
	case "issues", "labels":
		return "issues"
	case "merge_requests":
		return "mrs"
	case "releases":
		return "releases"
	case "packages":
		return "packages"
	case "pipelines", "jobs", "ci":
		return "pipelines"
	case "search":
		return "search"
	case "settings":
		return "settings"
	}
	return "code"
}
