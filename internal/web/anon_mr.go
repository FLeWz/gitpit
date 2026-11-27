package web

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"

	"gitpit/internal/ci"
	"gitpit/internal/issue"
	"gitpit/internal/mr"
	"gitpit/internal/repo"
	"gitpit/internal/settings"
	"gitpit/internal/user"
)

// Anonymous merge requests, web side (DESIGN §8.2). The edit token is the only credential of an anonymous
// author. It travels in the link query (GET) or the POST body, never in a redirect, and the page is served
// with Referrer-Policy no-referrer + no-store. CSRF tokens do not apply (no session, the token is the capability).

// anonPath matches the one repo path an anonymous author may open without read access.
var anonPath = regexp.MustCompile(`^merge_requests/[0-9]+/anon$`)

func (s *Server) anonRoutes() {
	m := s.RepoMux
	m.HandleFunc("GET /merge_requests/{n}/anon", s.anonPage)
	m.HandleFunc("POST /merge_requests/{n}/anon", s.anonPage)
	m.HandleFunc("GET /merge_requests/pending", s.mrH(true, s.mrPending))
	m.HandleFunc("POST /merge_requests/{n}/moderate", s.mrH(true, s.mrModerate))
	m.HandleFunc("POST /merge_requests/{n}/pipeline", s.mrH(true, s.mrRunPipeline))
	m.HandleFunc("GET /settings/anonymous", s.RequireRepo(repo.Admin, s.anonSettings))
	m.HandleFunc("POST /settings/anonymous", s.RequireRepo(repo.Admin, s.anonSettingsSave))
	m.HandleFunc("POST /settings/anonymous/bulk", s.RequireRepo(repo.Admin, s.anonBulk))
	m.HandleFunc("POST /settings/anonymous/ban", s.RequireRepo(repo.Admin, s.anonBan))
}

// anonPage is the token holder's whole UI: the MR title/state, its comments and a comment form.
func (s *Server) anonPage(w http.ResponseWriter, r *http.Request) {
	rp := RepoFrom(r)
	h := w.Header()
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	set, err := settings.Get(r.Context(), s.Pool)
	switch {
	case err != nil:
		s.Fail(w, r, err)
		return
	case !set.AllowAnonymousMRs || !rp.AnonymousMergeRequests || !rp.Public() || !rp.MergeRequestsEnabled:
		s.NotFound(w, r)
		return
	case !s.limit.Allow("anon-mr:" + s.ClientIP(r)):
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	iid := num(r, "n")
	token, flash := r.URL.Query().Get("token"), ""
	var body string
	if r.Method == http.MethodPost {
		token, body = r.PostFormValue("token"), r.PostFormValue("body")
		if err = s.mrs().AnonComment(r.Context(), rp, iid, token, body); err == nil {
			flash, body = "Comment added.", ""
		}
	}
	m, aerr := s.mrs().AuthToken(r.Context(), rp.ID, iid, token)
	if errors.Is(aerr, mr.ErrForbidden) {
		s.Forbidden(w, r)
		return
	} else if aerr != nil {
		s.Fail(w, r, aerr)
		return
	}
	cs, err2 := s.mrs().Comments(r.Context(), m.ID)
	if err2 != nil {
		s.Fail(w, r, err2)
		return
	}
	views := make([]mrCommentView, 0, len(cs))
	for _, c := range cs {
		if c.Kind == "comment" {
			views = append(views, mrCommentView{c, issue.RenderMarkdown(c.Body)})
		}
	}
	p, status := Page{Title: m.Title, Flash: flash, Data: map[string]any{"Repo": rp, "MR": m, "Comments": views, "Token": token, "Body": body}}, 200
	if msg, ok := inputErr(err); ok {
		p.Error, status = msg, http.StatusUnprocessableEntity
	} else if err != nil {
		s.Fail(w, r, err)
		return
	}
	s.Render(w, r, status, "mr_anon", p)
}

// ---- moderation queue (write access)

func (s *Server) mrPending(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	ms, err := s.mrs().Pending(r.Context(), u, rp)
	if s.mrFail(w, r, err) {
		return
	}
	s.Render(w, r, 200, "mr_pending", Page{Title: "Pending merge requests", Data: map[string]any{"Repo": rp, "MRs": ms, "IsAdmin": repo.Can(u, rp, repo.Admin)}})
}

func (s *Server) mrModerate(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	approve := r.PostFormValue("op") == "approve"
	err := s.mrs().Moderate(r.Context(), u, rp, num(r, "n"), approve)
	if err == nil && !approve {
		http.Redirect(w, r, mrURL(rp, "/pending"), http.StatusSeeOther)
		return
	}
	s.mrBack(w, r, rp, err)
}

// mrRunPipeline starts the pipeline an anonymous MR never gets automatically: untrusted (no masked or protected variables).
func (s *Server) mrRunPipeline(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	if !repo.Can(u, rp, repo.Write) || !rp.MergeRequestsEnabled || rp.Archived || s.CI == nil {
		s.Forbidden(w, r)
		return
	}
	m, err := s.mrs().Get(r.Context(), rp.ID, num(r, "n"))
	if err == nil && (m.Source != "anonymous" || m.State != "open") {
		err = user.InvalidError("only open anonymous merge requests need a manual pipeline")
	}
	if s.mrFail(w, r, err) {
		return
	}
	p, err := s.CI.Create(r.Context(), ci.NewPipeline{Repo: rp, Ref: mr.HeadRef(m.IID), SHA: m.HeadSHA, Before: m.BaseSHA, Source: "merge_request_event", Actor: u, Untrusted: true,
		Vars: map[string]string{"CI_MERGE_REQUEST_IID": strconv.FormatInt(m.IID, 10), "CI_MERGE_REQUEST_TARGET_BRANCH_NAME": m.TargetBranch, "CI_MERGE_REQUEST_SOURCE_BRANCH_NAME": ""}})
	if errors.Is(err, ci.ErrInvalid) || errors.Is(err, ci.ErrNoPipeline) {
		err = user.InvalidError(ciMsg(err))
	}
	if s.mrFail(w, r, err) {
		return
	}
	http.Redirect(w, r, pipesURL(rp, "/"+strconv.FormatInt(p.ID, 10)), http.StatusSeeOther)
}

// ---- repo settings: anonymous merge requests (repo admins)

func (s *Server) anonRender(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo, status int, p Page) {
	set, err := settings.Get(r.Context(), s.Pool)
	var bans []mr.Ban
	if err == nil {
		bans, err = s.mrs().Bans(r.Context(), u, rp)
	}
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	p.Title = "Anonymous merge requests · " + rp.Owner + "/" + rp.Name
	p.Data = map[string]any{"Repo": rp, "InstanceOn": set.AllowAnonymousMRs, "Set": set, "Bans": bans}
	s.Render(w, r, status, "repo_anon", p)
}

func (s *Server) anonSettings(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	s.anonRender(w, r, u, rp, 200, Page{})
}

// anonDone renders the page again with the outcome (Flash on success, Error on bad input).
func (s *Server) anonDone(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo, err error, flash string) {
	if err == nil {
		s.anonRender(w, r, u, rp, 200, Page{Flash: flash})
	} else if msg, ok := inputErr(err); ok {
		s.anonRender(w, r, u, rp, http.StatusUnprocessableEntity, Page{Error: msg})
	} else {
		s.mrFail(w, r, err)
	}
}

func (s *Server) anonSettingsSave(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	err := s.Repos.SetAnonymous(r.Context(), rp, r.PostFormValue("enabled") != "", r.PostFormValue("moderation") != "")
	s.anonDone(w, r, u, rp, err, "Saved.")
}

func (s *Server) anonBulk(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	del := r.PostFormValue("op") == "delete"
	n, err := s.mrs().BulkAnonymous(r.Context(), u, rp, del)
	s.anonDone(w, r, u, rp, err, fmt.Sprintf("%d anonymous merge request(s) %s.", n, map[bool]string{true: "deleted", false: "closed"}[del]))
}

func (s *Server) anonBan(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	on := r.PostFormValue("op") != "unban"
	err := s.mrs().SetBan(r.Context(), u, rp, r.PostFormValue("kind"), r.PostFormValue("value"), on)
	s.anonDone(w, r, u, rp, err, map[bool]string{true: "Banned.", false: "Unbanned."}[on])
}
