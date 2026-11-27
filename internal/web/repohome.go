package web

import (
	"net/http"
	"net/url"

	"gitpit/internal/auth"
	"gitpit/internal/repo"
)

// repoHome is the minimal repo page: clone URLs and empty-repo instructions.
// TODO(milestone 4): replace with the file tree + README view.
func (s *Server) repoHome(w http.ResponseWriter, r *http.Request) {
	rp := RepoFrom(r)
	refs, err := s.Repos.Git(rp).Refs(r.Context())
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	u := auth.UserFrom(r.Context())
	path := "/" + url.PathEscape(rp.Owner) + "/" + url.PathEscape(rp.Name) + ".git"
	s.Render(w, r, 200, "repo_home", Page{Title: rp.Owner + "/" + rp.Name, Data: map[string]any{
		"Repo": rp, "Empty": len(refs) == 0, "CanAdmin": repo.Can(u, rp, repo.Admin),
		"HTTPURL": s.Opts.BaseURL + path,
		"SSHURL":  "ssh://git@" + s.Opts.SSHHost + ":" + s.Opts.SSHPort + path,
	}})
}
