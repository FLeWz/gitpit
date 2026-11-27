package web

import (
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"gitpit/internal/issue"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

func (s *Server) issues() *issue.Store { return &issue.Store{DB: s.Pool} }

func (s *Server) issueRoutes() {
	m := s.RepoMux
	read, write := func(h issueHandler) http.HandlerFunc { return s.issueH(false, h) }, func(h issueHandler) http.HandlerFunc { return s.issueH(true, h) }
	m.HandleFunc("GET /issues", read(s.issueList))
	m.HandleFunc("GET /issues/new", write(s.issueNewForm))
	m.HandleFunc("POST /issues", write(s.issueCreate))
	m.HandleFunc("GET /issues/{n}", read(s.issuePage))
	m.HandleFunc("POST /issues/{n}", write(s.issueEdit))
	m.HandleFunc("POST /issues/{n}/state", write(s.issueState))
	m.HandleFunc("POST /issues/{n}/assignee", write(s.issueAssign))
	m.HandleFunc("POST /issues/{n}/labels", write(s.issueLabel))
	m.HandleFunc("POST /issues/{n}/comments", write(s.commentAdd))
	m.HandleFunc("POST /issues/{n}/comments/{c}", write(s.commentEdit))
	m.HandleFunc("POST /issues/{n}/comments/{c}/delete", write(s.commentDelete))
	m.HandleFunc("GET /labels", read(s.labelsPage))
	m.HandleFunc("POST /labels", write(s.labelSave))
	m.HandleFunc("POST /labels/{id}", write(s.labelSave))
	m.HandleFunc("POST /labels/{id}/delete", write(s.labelDelete))
}

type issueHandler func(http.ResponseWriter, *http.Request, *user.User, *repo.Repo)

// issueH: issues off -> 404 (before anything else); needUser: anonymous -> login. Permissions
// beyond "logged in" are enforced by the issue package (ErrForbidden -> 403).
func (s *Server) issueH(needUser bool, h issueHandler) http.HandlerFunc {
	return s.RequireRepo(repo.Read, func(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
		switch {
		case !rp.IssuesEnabled:
			s.NotFound(w, r)
		case needUser && u == nil:
			http.Redirect(w, r, "/login", http.StatusSeeOther)
		default:
			h(w, r, u, rp)
		}
	})
}

// issueFail maps package errors to pages; false if err was nil.
func (s *Server) issueFail(w http.ResponseWriter, r *http.Request, err error) bool {
	switch msg, ok := inputErr(err); {
	case err == nil:
		return false
	case errors.Is(err, issue.ErrNotFound):
		s.NotFound(w, r)
	case errors.Is(err, issue.ErrForbidden):
		s.Forbidden(w, r)
	case ok:
		s.Render(w, r, http.StatusUnprocessableEntity, "error", Page{Title: "Invalid input", Error: msg})
	default:
		s.Fail(w, r, err)
	}
	return true
}

func num(r *http.Request, key string) int64 {
	n, _ := strconv.ParseInt(r.PathValue(key), 10, 64)
	return n
}

func issuesURL(rp *repo.Repo, suffix string) string { return repoURL(rp, "/issues"+suffix) }

func (s *Server) issueList(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	q := r.URL.Query()
	f := issue.Filter{State: q.Get("state"), Label: q.Get("label"), Assignee: q.Get("assignee"), Author: q.Get("author"),
		Query: strings.TrimSpace(q.Get("q"))}
	f.Page, _ = strconv.Atoi(q.Get("page"))
	res, err := s.issues().List(r.Context(), rp.ID, f)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	labels, err := s.issues().Labels(r.Context(), rp.ID)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	state := "open"
	if f.State == "closed" {
		state = "closed"
	}
	link := func(v url.Values) string { return issuesURL(rp, "?"+v.Encode()) }
	tab := func(st string) string { v := cloneQuery(q); v.Set("state", st); v.Del("page"); return link(v) }
	page := func(p int) string { v := cloneQuery(q); v.Set("page", strconv.Itoa(p)); return link(v) }
	s.Render(w, r, 200, "issues", Page{Title: "Issues · " + rp.Owner + "/" + rp.Name, Data: map[string]any{
		"Repo": rp, "Res": res, "Filter": f, "State": state, "Labels": labels, "CanCreate": u != nil && !rp.Archived,
		"OpenURL": tab("open"), "ClosedURL": tab("closed"), "PrevURL": page(res.Page - 1), "NextURL": page(res.Page + 1),
	}})
}

func cloneQuery(q url.Values) url.Values {
	v := url.Values{}
	for k, x := range q {
		v[k] = x
	}
	return v
}

func (s *Server) issueNewForm(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	s.Render(w, r, 200, "issue_new", Page{Title: "New issue", Data: map[string]any{"Repo": rp}})
}

func (s *Server) issueCreate(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	title, body := r.PostFormValue("title"), r.PostFormValue("body")
	i, err := s.issues().Create(r.Context(), u, rp, title, body)
	if msg, ok := inputErr(err); ok {
		s.Render(w, r, http.StatusUnprocessableEntity, "issue_new", Page{Title: "New issue", Error: msg,
			Data: map[string]any{"Repo": rp, "Title": title, "Body": body}})
		return
	}
	if s.issueFail(w, r, err) {
		return
	}
	http.Redirect(w, r, issuesURL(rp, "/"+strconv.FormatInt(i.Number, 10)), http.StatusSeeOther)
}

type commentView struct {
	*issue.Comment
	HTML    template.HTML
	CanEdit bool
}

func (s *Server) issuePage(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	st := s.issues()
	i, err := st.Get(r.Context(), rp.ID, num(r, "n"))
	if s.issueFail(w, r, err) {
		return
	}
	cs, err := st.Comments(r.Context(), i.ID)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	base := issuesURL(rp, "")
	live := u != nil && !rp.Archived
	canWrite := live && repo.Can(u, rp, repo.Write)
	isAdmin := live && repo.Can(u, rp, repo.Admin)
	views := make([]commentView, len(cs))
	for k, c := range cs {
		views[k] = commentView{c, issue.RenderMarkdownIn(c.Body, base), live && (u.ID == c.AuthorID || isAdmin)}
	}
	d := map[string]any{"Repo": rp, "Issue": i, "HTML": issue.RenderMarkdownIn(i.Body, base), "Comments": views, "Base": base + "/" + strconv.FormatInt(i.Number, 10),
		"CanComment": live, "CanEdit": live && (u.ID == i.AuthorID || canWrite), "CanWrite": canWrite}
	if canWrite {
		if d["Assignable"], err = st.Assignable(r.Context(), rp); err != nil {
			s.Fail(w, r, err)
			return
		}
		all, err := st.Labels(r.Context(), rp.ID)
		if err != nil {
			s.Fail(w, r, err)
			return
		}
		has := map[int64]bool{}
		for _, l := range i.Labels {
			has[l.ID] = true
		}
		var free []issue.Label
		for _, l := range all {
			if !has[l.ID] {
				free = append(free, l)
			}
		}
		d["FreeLabels"] = free
	}
	s.Render(w, r, 200, "issue", Page{Title: i.Title + " · " + rp.Owner + "/" + rp.Name, Data: d})
}

// back redirects to the issue page after a successful POST.
func (s *Server) back(w http.ResponseWriter, r *http.Request, rp *repo.Repo, err error) {
	if !s.issueFail(w, r, err) {
		http.Redirect(w, r, issuesURL(rp, "/"+strconv.FormatInt(num(r, "n"), 10)), http.StatusSeeOther)
	}
}

func (s *Server) issueEdit(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	s.back(w, r, rp, s.issues().Update(r.Context(), u, rp, num(r, "n"), r.PostFormValue("title"), r.PostFormValue("body")))
}

func (s *Server) issueState(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	var err error
	if r.PostFormValue("state") == "closed" {
		err = s.issues().Close(r.Context(), u, rp, num(r, "n"))
	} else {
		err = s.issues().Reopen(r.Context(), u, rp, num(r, "n"))
	}
	s.back(w, r, rp, err)
}

func (s *Server) issueAssign(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	id, _ := strconv.ParseInt(r.PostFormValue("assignee"), 10, 64)
	s.back(w, r, rp, s.issues().SetAssignee(r.Context(), u, rp, num(r, "n"), id))
}

func (s *Server) issueLabel(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	id, _ := strconv.ParseInt(r.PostFormValue("label"), 10, 64)
	var err error
	if r.PostFormValue("op") == "remove" {
		err = s.issues().Detach(r.Context(), u, rp, num(r, "n"), id)
	} else {
		err = s.issues().Attach(r.Context(), u, rp, num(r, "n"), id)
	}
	s.back(w, r, rp, err)
}

func (s *Server) commentAdd(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	s.back(w, r, rp, s.issues().AddComment(r.Context(), u, rp, num(r, "n"), r.PostFormValue("body")))
}

func (s *Server) commentEdit(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	s.back(w, r, rp, s.issues().EditComment(r.Context(), u, rp, num(r, "n"), num(r, "c"), r.PostFormValue("body")))
}

func (s *Server) commentDelete(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	s.back(w, r, rp, s.issues().DeleteComment(r.Context(), u, rp, num(r, "n"), num(r, "c")))
}

// ---- labels

func (s *Server) labelsPage(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	labels, err := s.issues().Labels(r.Context(), rp.ID)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	s.Render(w, r, 200, "labels", Page{Title: "Labels · " + rp.Owner + "/" + rp.Name, Data: map[string]any{
		"Repo": rp, "Labels": labels, "CanManage": u != nil && !rp.Archived && repo.Can(u, rp, repo.Write), "Issues": issuesURL(rp, "")}})
}

// labelSave creates (POST /labels) or updates (POST /labels/{id}).
func (s *Server) labelSave(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	name, color := r.PostFormValue("name"), r.PostFormValue("color")
	var err error
	if r.PathValue("id") == "" {
		err = s.issues().CreateLabel(r.Context(), u, rp, name, color)
	} else {
		err = s.issues().UpdateLabel(r.Context(), u, rp, num(r, "id"), name, color)
	}
	if !s.issueFail(w, r, err) {
		http.Redirect(w, r, repoURL(rp, "/labels"), http.StatusSeeOther)
	}
}

func (s *Server) labelDelete(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	if !s.issueFail(w, r, s.issues().DeleteLabel(r.Context(), u, rp, num(r, "id"))) {
		http.Redirect(w, r, repoURL(rp, "/labels"), http.StatusSeeOther)
	}
}
