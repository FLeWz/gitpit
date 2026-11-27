package web

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"

	"gitpit/internal/ci"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

// Repo CI settings (variables, runners, registration tokens) and the instance-wide /admin/runners.

func (s *Server) ciSettingsRoutes() {
	m := s.RepoMux
	m.HandleFunc("GET /settings/ci", s.ciH(repo.Admin, func(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
		s.ciSettingsRender(w, r, rp, 200, Page{}, "")
	}))
	m.HandleFunc("POST /settings/ci/variables", s.ciH(repo.Admin, s.varSave))
	m.HandleFunc("POST /settings/ci/variables/delete", s.ciH(repo.Admin, s.varDelete))
	m.HandleFunc("POST /settings/ci/tokens", s.ciH(repo.Admin, s.repoTokenNew))
	m.HandleFunc("POST /settings/ci/tokens/{id}/delete", s.ciH(repo.Admin, s.repoTokenDelete))
	m.HandleFunc("POST /settings/ci/runners/{id}/delete", s.ciH(repo.Admin, s.repoRunnerDelete))

	s.Mux.HandleFunc("GET /admin/runners", s.RequireAdmin(func(w http.ResponseWriter, r *http.Request, u *user.User) {
		s.adminRunnersRender(w, r, 200, Page{}, "")
	}))
	s.Mux.HandleFunc("POST /admin/runners/tokens", s.RequireAdmin(s.adminTokenNew))
	s.Mux.HandleFunc("POST /admin/runners/tokens/{id}/delete", s.RequireAdmin(s.adminTokenDelete))
	s.Mux.HandleFunc("POST /admin/runners/{id}/delete", s.RequireAdmin(s.adminRunnerDelete))
}

// secret is a registration token shown once (empty = none to show).
func (s *Server) ciSettingsRender(w http.ResponseWriter, r *http.Request, rp *repo.Repo, status int, p Page, secret string) {
	ctx := r.Context()
	vars, err := s.CI.ListVariables(ctx, rp.ID)
	var toks []ci.RegToken
	var runners []*ci.Runner
	if err == nil {
		toks, err = s.CI.ListRegistrationTokens(ctx, &rp.ID)
	}
	if err == nil {
		runners, err = s.CI.ListRunners(ctx, &rp.ID)
	}
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	p.Title = "CI settings · " + rp.Owner + "/" + rp.Name
	p.Data = map[string]any{"Repo": rp, "Vars": vars, "Tokens": toks, "Runners": runners, "Secret": secret, "BaseURL": s.Opts.BaseURL}
	s.Render(w, r, status, "repo_ci_settings", p)
}

// ciSettingsDone: success -> page with flash, invalid input -> 422 with message.
func (s *Server) ciSettingsDone(w http.ResponseWriter, r *http.Request, rp *repo.Repo, err error, flash string) {
	if err == nil {
		s.ciSettingsRender(w, r, rp, 200, Page{Flash: flash}, "")
	} else if errors.Is(err, ci.ErrInvalid) {
		s.ciSettingsRender(w, r, rp, http.StatusUnprocessableEntity, Page{Error: ciMsg(err)}, "")
	} else {
		s.Fail(w, r, err)
	}
}

// varSave never echoes the submitted value back, even on error.
func (s *Server) varSave(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	err := s.CI.SetVariable(r.Context(), rp.ID, r.PostFormValue("key"), r.PostFormValue("value"),
		r.PostFormValue("masked") != "", r.PostFormValue("protected") != "")
	s.ciSettingsDone(w, r, rp, err, "Variable saved.")
}

func (s *Server) varDelete(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	s.ciSettingsDone(w, r, rp, s.CI.DeleteVariable(r.Context(), rp.ID, r.PostFormValue("key")), "Variable deleted.")
}

func (s *Server) repoTokenNew(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	tok, _, err := s.CI.NewRegistrationToken(r.Context(), &rp.ID)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	s.ciSettingsRender(w, r, rp, 200, Page{Flash: "Registration token created. Copy it now: it is not shown again."}, tok)
}

func (s *Server) repoTokenDelete(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	s.ciSettingsDone(w, r, rp, s.CI.DeleteRegistrationToken(r.Context(), num(r, "id"), &rp.ID), "Token revoked.")
}

func (s *Server) repoRunnerDelete(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	s.ciSettingsDone(w, r, rp, s.CI.DeleteRunner(r.Context(), num(r, "id"), &rp.ID), "Runner removed.")
}

// ---- /admin/runners

type vmImage struct {
	Name string
	Size int64
}

func (s *Server) adminRunnersRender(w http.ResponseWriter, r *http.Request, status int, p Page, secret string) {
	if s.CI == nil {
		s.NotFound(w, r)
		return
	}
	ctx := r.Context()
	runners, err := s.CI.ListRunners(ctx, nil)
	var toks []ci.RegToken
	if err == nil {
		toks, err = s.CI.ListRegistrationTokens(ctx, nil)
	}
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	var imgs []vmImage
	files, _ := filepath.Glob(filepath.Join(s.Opts.DataDir, "vm", "images", "*.qcow2"))
	for _, f := range files {
		if st, err := os.Stat(f); err == nil && st.Mode().IsRegular() {
			imgs = append(imgs, vmImage{filepath.Base(f), st.Size()})
		}
	}
	p.Title = "Runners"
	p.Data = map[string]any{"Runners": runners, "Tokens": toks, "Secret": secret, "BaseURL": s.Opts.BaseURL, "Images": imgs}
	s.Render(w, r, status, "admin_runners", p)
}

func (s *Server) adminTokenNew(w http.ResponseWriter, r *http.Request, u *user.User) {
	if s.CI == nil {
		s.NotFound(w, r)
		return
	}
	tok, _, err := s.CI.NewRegistrationToken(r.Context(), nil)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	s.adminRunnersRender(w, r, 200, Page{Flash: "Registration token created. Copy it now: it is not shown again."}, tok)
}

func (s *Server) adminTokenDelete(w http.ResponseWriter, r *http.Request, u *user.User) {
	s.adminDone(w, r, func() error { return s.CI.DeleteRegistrationToken(r.Context(), num(r, "id"), nil) }, "Token revoked.")
}

func (s *Server) adminRunnerDelete(w http.ResponseWriter, r *http.Request, u *user.User) {
	s.adminDone(w, r, func() error { return s.CI.DeleteRunner(r.Context(), num(r, "id"), nil) }, "Runner removed.")
}

func (s *Server) adminDone(w http.ResponseWriter, r *http.Request, f func() error, flash string) {
	if s.CI == nil {
		s.NotFound(w, r)
		return
	}
	if err := f(); err != nil {
		s.Fail(w, r, err)
		return
	}
	s.adminRunnersRender(w, r, 200, Page{Flash: flash}, "")
}
