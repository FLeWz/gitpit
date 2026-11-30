package web

import (
	"net/http"

	"gitpit/internal/pages"
	"gitpit/internal/repo"
	"gitpit/internal/settings"
	"gitpit/internal/user"
)

// Repo settings → Pages (repo admins; archived repos allowed). Serving lives in internal/pages.

func (s *Server) pagesRoutes() {
	s.RepoMux.HandleFunc("GET /settings/pages", s.RequireRepo(repo.Admin, s.pagesSettings))
	s.RepoMux.HandleFunc("POST /settings/pages", s.RequireRepo(repo.Admin, s.pagesSave))
}

// pagesRender shows the form; in is what the form holds (stored config, or the submitted values after an error).
func (s *Server) pagesRender(w http.ResponseWriter, r *http.Request, rp *repo.Repo, status int, p Page, in *pages.Config) {
	ctx := r.Context()
	cur, had, on, err := pages.Get(ctx, s.Pool, rp.ID)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	g := s.Repos.Git(rp)
	if in == nil {
		in = &cur
		if !had {
			in2 := pages.Defaults(rp.DefaultBranch)
			if _, err := g.ResolveRef(ctx, "gh-pages"); err == nil {
				in2.Branch = "gh-pages"
			}
			in = &in2
		}
	}
	d := map[string]any{"Repo": rp, "In": in, "InstanceOn": on, "Live": cur.Enabled && had && on, "URL": s.Pages.URL(rp.Owner, rp.Name),
		"NeedAck": rp.Visibility == "private" && !cur.HTTPSAck, "Private": rp.Visibility == "private"}
	if d["Live"].(bool) {
		if sha, err := g.ResolveRef(ctx, cur.Branch); err == nil {
			d["Sha"] = sha
			if c, err := g.Commit(ctx, sha); err == nil {
				d["Commit"] = c
			}
		} else {
			d["BranchMissing"] = true
		}
	}
	p.Title = "Pages · " + rp.Owner + "/" + rp.Name
	p.Data = d
	s.Render(w, r, status, "repo_pages", p)
}

func (s *Server) pagesSettings(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	s.pagesRender(w, r, rp, 200, Page{}, nil)
}

func (s *Server) pagesSave(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	in := pages.Config{Enabled: r.PostFormValue("enabled") == "on", Branch: r.PostFormValue("branch"), Folder: r.PostFormValue("folder"),
		IndexFile: r.PostFormValue("index_file"), NotFoundFile: r.PostFormValue("not_found_file")}
	set, err := settings.Get(r.Context(), s.Pool)
	if err == nil && !set.PagesEnabled {
		err = user.InvalidError("Pages is turned off for this instance (administrator setting)")
	}
	if err == nil {
		err = pages.Save(r.Context(), s.Pool, rp.ID, u.ID, rp.Visibility == "private", in, r.PostFormValue("ack") == "on")
	}
	if msg, ok := inputErr(err); ok {
		s.pagesRender(w, r, rp, http.StatusUnprocessableEntity, Page{Error: msg}, &in)
		return
	}
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	s.pagesRender(w, r, rp, 200, Page{Flash: "Pages settings saved."}, nil)
}

// pagesURL is the public URL for the About sidebar ("" unless Pages is live for the repo).
func (s *Server) pagesURL(r *http.Request, rp *repo.Repo) string {
	c, had, on, err := pages.Get(r.Context(), s.Pool, rp.ID)
	if err != nil || !had || !on || !c.Enabled {
		return ""
	}
	return s.Pages.URL(rp.Owner, rp.Name)
}
