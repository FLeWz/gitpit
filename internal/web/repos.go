package web

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"gitpit/internal/auth"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

func repoURL(rp *repo.Repo, suffix string) string {
	return "/" + url.PathEscape(rp.Owner) + "/" + url.PathEscape(rp.Name) + suffix
}

// profile renders /<user> (and / for yourself): only repos the viewer can read.
func (s *Server) profile(w http.ResponseWriter, r *http.Request, username string) {
	if user.ValidUsername(username) != nil { // also keeps emails out of the login lookup
		s.NotFound(w, r)
		return
	}
	owner, err := user.ByUsername(r.Context(), s.Pool, username)
	if errors.Is(err, user.ErrNotFound) {
		s.NotFound(w, r)
		return
	}
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	q := r.URL.Query()
	opts := repo.ListOpts{Search: strings.TrimSpace(q.Get("q")), Sort: q.Get("sort"), Visibility: q.Get("visibility")}
	if opts.Sort != "name" {
		opts.Sort = "updated"
	}
	if opts.Visibility != "public" && opts.Visibility != "private" {
		opts.Visibility = ""
	}
	viewer := auth.UserFrom(r.Context())
	repos, err := s.Repos.ListForUser(r.Context(), viewer, owner.ID, opts)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	initial, _ := utf8.DecodeRuneInString(strings.ToUpper(owner.Username))
	s.Render(w, r, 200, "profile", Page{Rail: true, Title: owner.Username, Data: map[string]any{
		"Owner": owner, "Initial": string(initial), "Repos": repos, "Opts": opts,
		"Self": viewer != nil && viewer.ID == owner.ID,
	}})
}

// ---- /new

func (s *Server) newRepoForm(w http.ResponseWriter, r *http.Request, u *user.User) {
	s.Render(w, r, 200, "repo_new", Page{Title: "New repository", Data: map[string]any{"Visibility": "private", "Readme": true}})
}

func (s *Server) newRepoSubmit(w http.ResponseWriter, r *http.Request, u *user.User) {
	name := strings.TrimSpace(r.PostFormValue("name"))
	o := repo.CreateOpts{Description: strings.TrimSpace(r.PostFormValue("description")), Visibility: r.PostFormValue("visibility"), DefaultBranch: strings.TrimSpace(r.PostFormValue("default_branch")),
		Readme: r.PostFormValue("readme") != "", Gitignore: r.PostFormValue("gitignore") != ""}
	var rp *repo.Repo
	var err error
	if iu := strings.TrimSpace(r.PostFormValue("import_url")); iu != "" {
		rp, err = s.Repos.StartImport(r.Context(), u, name, repo.ImportOpts{URL: iu, Description: o.Description, Visibility: o.Visibility,
			Username: strings.TrimSpace(r.PostFormValue("import_username")), Token: r.PostFormValue("import_token")})
	} else {
		rp, err = s.Repos.Create(r.Context(), u, name, o)
	}
	if err == nil {
		http.Redirect(w, r, repoURL(rp, ""), http.StatusSeeOther)
		return
	}
	msg, ok := inputErr(err)
	if !ok {
		s.Fail(w, r, err)
		return
	}
	s.Render(w, r, http.StatusUnprocessableEntity, "repo_new", Page{Title: "New repository", Error: msg, Data: map[string]any{
		"Name": name, "Description": o.Description, "Visibility": o.Visibility, "Readme": o.Readme, "Gitignore": o.Gitignore}})
}

// ---- /<owner>/<repo>/settings

func (s *Server) settingsRender(w http.ResponseWriter, r *http.Request, rp *repo.Repo, status int, p Page) {
	p.Title = "Settings · " + rp.Owner + "/" + rp.Name
	p.Data = map[string]any{"Strategies": []string{"merge", "squash", "rebase"}, "Repo": rp, "IsOwner": repo.Can(auth.UserFrom(r.Context()), rp, repo.Owner)}
	s.Render(w, r, status, "repo_settings", p)
}

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	s.settingsRender(w, r, rp, 200, Page{})
}

// settingsDone shows the settings page with the outcome of an action (Flash on success, Error on bad input).
func (s *Server) settingsDone(w http.ResponseWriter, r *http.Request, rp *repo.Repo, err error, flash string) {
	if err == nil {
		s.settingsRender(w, r, rp, 200, Page{Flash: flash})
	} else if msg, ok := inputErr(err); ok {
		s.settingsRender(w, r, rp, http.StatusUnprocessableEntity, Page{Error: msg})
	} else {
		s.Fail(w, r, err)
	}
}

func (s *Server) settingsSave(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	topics, err := repo.ParseTopics(r.PostFormValue("topics"))
	if err == nil {
		err = s.Repos.UpdateSettings(r.Context(), rp, repo.Settings{
			Description:          strings.TrimSpace(r.PostFormValue("description")),
			Visibility:           r.PostFormValue("visibility"),
			DefaultBranch:        strings.TrimSpace(r.PostFormValue("default_branch")),
			MergeRequestsEnabled: r.PostFormValue("merge_requests") != "",
			IssuesEnabled:        r.PostFormValue("issues") != "",
			MRMergeStrategy:      r.PostFormValue("merge_strategy"),
			Website:              strings.TrimSpace(r.PostFormValue("website")),
			Topics:               topics,
		})
	}
	s.settingsDone(w, r, rp, err, "Settings saved.")
}

func (s *Server) settingsArchive(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	archive := !rp.Archived
	err := s.Repos.SetArchived(r.Context(), rp, archive)
	s.settingsDone(w, r, rp, err, map[bool]string{true: "Repository archived (read-only).", false: "Repository unarchived."}[archive])
}

func (s *Server) settingsRename(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	if err := s.Repos.Rename(r.Context(), rp, strings.TrimSpace(r.PostFormValue("name"))); err != nil {
		s.settingsDone(w, r, rp, err, "")
		return
	}
	http.Redirect(w, r, repoURL(rp, "/settings"), http.StatusSeeOther)
}

func (s *Server) settingsTransfer(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	to, err := user.ByUsername(r.Context(), s.Pool, strings.TrimSpace(r.PostFormValue("username")))
	if errors.Is(err, user.ErrNotFound) {
		err = user.InvalidError("no such user")
	}
	if err == nil && r.PostFormValue("confirm") != rp.Owner+"/"+rp.Name {
		err = user.InvalidError("type owner/name to confirm the transfer")
	}
	if err == nil {
		err = s.Repos.Transfer(r.Context(), rp, to)
	}
	if err != nil {
		s.settingsDone(w, r, rp, err, "")
		return
	}
	http.Redirect(w, r, repoURL(rp, ""), http.StatusSeeOther)
}

func (s *Server) settingsDelete(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	if r.PostFormValue("confirm") != rp.Owner+"/"+rp.Name {
		s.settingsDone(w, r, rp, user.InvalidError("type owner/name to confirm the deletion"), "")
		return
	}
	if err := s.Repos.Delete(r.Context(), rp); err != nil {
		s.Fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// ---- collaborators

func (s *Server) collabRender(w http.ResponseWriter, r *http.Request, rp *repo.Repo, status int, p Page) {
	cs, err := s.Repos.Collaborators(r.Context(), rp)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	p.Title = "Collaborators · " + rp.Owner + "/" + rp.Name
	p.Data = map[string]any{"Repo": rp, "Collabs": cs}
	s.Render(w, r, status, "repo_collaborators", p)
}

func (s *Server) collabPage(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	s.collabRender(w, r, rp, 200, Page{})
}

func (s *Server) collabDone(w http.ResponseWriter, r *http.Request, rp *repo.Repo, err error, flash string) {
	if err == nil {
		s.collabRender(w, r, rp, 200, Page{Flash: flash})
	} else if msg, ok := inputErr(err); ok {
		s.collabRender(w, r, rp, http.StatusUnprocessableEntity, Page{Error: msg})
	} else {
		s.Fail(w, r, err)
	}
}

func (s *Server) collabSet(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	err := s.Repos.SetCollaborator(r.Context(), rp, r.PostFormValue("username"), r.PostFormValue("level"))
	s.collabDone(w, r, rp, err, "Collaborator saved.")
}

func (s *Server) collabRemove(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	id, _ := strconv.ParseInt(r.PathValue("uid"), 10, 64)
	s.collabDone(w, r, rp, s.Repos.RemoveCollaborator(r.Context(), rp, id), "Collaborator removed.")
}
