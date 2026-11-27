package web

import (
	"net/http"
	"strconv"

	"gitpit/internal/repo"
	"gitpit/internal/user"
)

// Branch protection rules: /<o>/<r>/settings/branches (Admin).

func (s *Server) branchProtectionRoutes() {
	m := s.RepoMux
	m.HandleFunc("GET /settings/branches", s.RequireRepo(repo.Admin, func(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
		s.bpRender(w, r, rp, 200, Page{})
	}))
	m.HandleFunc("POST /settings/branches", s.RequireRepo(repo.Admin, s.bpSave))
	m.HandleFunc("POST /settings/branches/{id}/delete", s.RequireRepo(repo.Admin, s.bpDelete))
}

func (s *Server) bpRender(w http.ResponseWriter, r *http.Request, rp *repo.Repo, status int, p Page) {
	rules, err := repo.ListProtections(r.Context(), s.Repos.DB, rp.ID)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	p.Title = "Protected branches · " + rp.Owner + "/" + rp.Name
	p.Data = map[string]any{"Repo": rp, "Rules": rules}
	s.Render(w, r, status, "repo_branches", p)
}

func (s *Server) bpDone(w http.ResponseWriter, r *http.Request, rp *repo.Repo, err error, flash string) {
	if err == nil {
		s.bpRender(w, r, rp, 200, Page{Flash: flash})
	} else if msg, ok := inputErr(err); ok {
		s.bpRender(w, r, rp, http.StatusUnprocessableEntity, Page{Error: msg})
	} else {
		s.Fail(w, r, err)
	}
}

// bpSave adds or updates (same pattern) a rule.
func (s *Server) bpSave(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	err := s.Repos.SaveProtection(r.Context(), rp, repo.Protection{Pattern: r.PostFormValue("pattern"),
		BlockForcePush: r.PostFormValue("block_force_push") != "", RequireMR: r.PostFormValue("require_mr") != "", RequirePipeline: r.PostFormValue("require_pipeline") != ""})
	s.bpDone(w, r, rp, err, "Rule saved.")
}

func (s *Server) bpDelete(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	s.bpDone(w, r, rp, s.Repos.DeleteProtection(r.Context(), rp, id), "Rule deleted.")
}
