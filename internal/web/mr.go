package web

import (
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"gitpit/internal/git"
	"gitpit/internal/issue"
	"gitpit/internal/mr"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

func (s *Server) mrs() *mr.Store { return &mr.Store{DB: s.Pool, Git: s.Repos.Git} }

func mrURL(rp *repo.Repo, suffix string) string { return repoURL(rp, "/merge_requests"+suffix) }

func (s *Server) mrRoutes() {
	m := s.RepoMux
	read, write := func(h issueHandler) http.HandlerFunc { return s.mrH(false, h) }, func(h issueHandler) http.HandlerFunc { return s.mrH(true, h) }
	m.HandleFunc("GET /merge_requests", read(s.mrList))
	m.HandleFunc("GET /merge_requests/new", write(s.mrNewForm))
	m.HandleFunc("POST /merge_requests", write(s.mrCreate))
	m.HandleFunc("GET /merge_requests/{n}", read(s.mrPage))
	m.HandleFunc("POST /merge_requests/{n}/comments", write(s.mrComment))
	m.HandleFunc("POST /merge_requests/{n}/approve", write(s.mrApprove))
	m.HandleFunc("POST /merge_requests/{n}/state", write(s.mrState))
	m.HandleFunc("POST /merge_requests/{n}/merge", write(s.mrMerge))
	s.anonRoutes()
}

// mrH gates every MR route. MRs off -> 404, except that repo admins may still read existing MRs (GET).
// needUser: anonymous -> login. Other permissions are enforced by the mr package (ErrForbidden -> 403).
func (s *Server) mrH(needUser bool, h issueHandler) http.HandlerFunc {
	return s.RequireRepo(repo.Read, func(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
		switch {
		case !rp.MergeRequestsEnabled && !(r.Method == http.MethodGet && !strings.HasSuffix(r.URL.Path, "/new") && repo.Can(u, rp, repo.Admin)):
			s.NotFound(w, r)
		case needUser && u == nil:
			http.Redirect(w, r, "/login", http.StatusSeeOther)
		default:
			h(w, r, u, rp)
		}
	})
}

func (s *Server) mrFail(w http.ResponseWriter, r *http.Request, err error) bool {
	switch msg, ok := inputErr(err); {
	case err == nil:
		return false
	case errors.Is(err, mr.ErrNotFound):
		s.NotFound(w, r)
	case errors.Is(err, mr.ErrForbidden):
		s.Forbidden(w, r)
	case ok:
		s.Render(w, r, http.StatusUnprocessableEntity, "error", Page{Title: "Invalid input", Error: msg})
	default:
		s.Fail(w, r, err)
	}
	return true
}

// mrBack redirects to the MR page (optionally a tab) after a successful POST.
func (s *Server) mrBack(w http.ResponseWriter, r *http.Request, rp *repo.Repo, err error) {
	if s.mrFail(w, r, err) {
		return
	}
	loc := mrURL(rp, "/"+strconv.FormatInt(num(r, "n"), 10))
	if t := r.PostFormValue("tab"); t == "files" || t == "commits" {
		loc += "?tab=" + t
	}
	http.Redirect(w, r, loc, http.StatusSeeOther)
}

func (s *Server) mrList(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	q := r.URL.Query()
	f := mr.Filter{State: q.Get("state"), Author: q.Get("author"), Query: strings.TrimSpace(q.Get("q"))}
	f.Page, _ = strconv.Atoi(q.Get("page"))
	res, err := s.mrs().List(r.Context(), rp.ID, f)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	state := "open"
	if f.State == "closed" || f.State == "merged" {
		state = f.State
	}
	link := func(v url.Values) string { return mrURL(rp, "?"+v.Encode()) }
	tab := func(st string) string { v := cloneQuery(q); v.Set("state", st); v.Del("page"); return link(v) }
	page := func(p int) string { v := cloneQuery(q); v.Set("page", strconv.Itoa(p)); return link(v) }
	pending := 0
	if u != nil && repo.Can(u, rp, repo.Write) {
		ps, _ := s.mrs().Pending(r.Context(), u, rp)
		pending = len(ps)
	}
	s.Render(w, r, 200, "mr_list", Page{Title: "Merge requests · " + rp.Owner + "/" + rp.Name, Data: map[string]any{"Pending": pending,
		"Repo": rp, "Res": res, "Filter": f, "State": state, "CanCreate": u != nil && rp.MergeRequestsEnabled && !rp.Archived,
		"OpenURL": tab("open"), "MergedURL": tab("merged"), "ClosedURL": tab("closed"), "PrevURL": page(res.Page - 1), "NextURL": page(res.Page + 1)}})
}

func (s *Server) branchNames(r *http.Request, rp *repo.Repo) []string {
	refs, _ := s.Repos.Git(rp).Refs(r.Context())
	var out []string
	for _, ref := range refs {
		if ref.Kind == "branch" {
			out = append(out, ref.Name)
		}
	}
	return out
}

// mrNewForm: pick source and target; once both are picked it shows what the MR would contain.
func (s *Server) mrNewForm(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	q := r.URL.Query()
	src, tgt := q.Get("source"), q.Get("target")
	if tgt == "" {
		tgt = rp.DefaultBranch
	}
	d := map[string]any{"Repo": rp, "Branches": s.branchNames(r, rp), "Source": src, "Target": tgt, "Title": q.Get("title"), "Body": ""}
	if src != "" && src != tgt {
		g := s.Repos.Git(rp)
		h, e1 := g.ResolveRef(r.Context(), "refs/heads/"+src)
		t, e2 := g.ResolveRef(r.Context(), "refs/heads/"+tgt)
		if e1 == nil && e2 == nil {
			base, err := g.MergeBase(r.Context(), t, h)
			if err != nil {
				base = ""
			}
			commits, _ := commitsSince(r, g, base, h)
			d["Commits"] = commits
			if base != "" {
				if fs, err := g.Diff(r.Context(), base, h); err == nil {
					d["Files"] = len(fs)
				}
			}
			if len(commits) > 0 && d["Title"] == "" {
				d["Title"] = commits[len(commits)-1].Subject() // oldest commit of the branch
				if len(commits) == 1 {
					d["Title"] = commits[0].Subject()
				}
			}
		}
	}
	s.Render(w, r, 200, "mr_new", Page{Title: "New merge request", Data: d})
}

const maxCommitsShown = 250

func commitsSince(r *http.Request, g git.Repo, base, head string) ([]git.Commit, error) {
	if base == "" {
		return g.Log(r.Context(), head, "", 0, maxCommitsShown)
	}
	return g.CommitsBetween(r.Context(), base, head, maxCommitsShown)
}

func (s *Server) mrCreate(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	src, tgt, title, body := r.PostFormValue("source"), r.PostFormValue("target"), r.PostFormValue("title"), r.PostFormValue("body")
	m, err := s.mrs().Create(r.Context(), u, rp, src, tgt, title, body)
	if msg, ok := inputErr(err); ok {
		s.Render(w, r, http.StatusUnprocessableEntity, "mr_new", Page{Title: "New merge request", Error: msg, Data: map[string]any{
			"Repo": rp, "Branches": s.branchNames(r, rp), "Source": src, "Target": tgt, "Title": title, "Body": body}})
		return
	}
	if s.mrFail(w, r, err) {
		return
	}
	http.Redirect(w, r, mrURL(rp, "/"+strconv.FormatInt(m.IID, 10)), http.StatusSeeOther)
}

// ---- MR page

type mrCommentView struct {
	*mr.Comment
	HTML template.HTML
}

// mrLine is one diff row; Comments are the inline comments anchored at (Path, Side, N).
type mrLine struct {
	git.DiffLine
	Path, Side string
	N          int
	Comments   []mrCommentView
}

type mrHunk struct {
	Header string
	Lines  []mrLine
}

type mrFile struct {
	git.FileDiff
	Path      string
	HunkViews []mrHunk
}

func (s *Server) mrPage(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	ctx, st := r.Context(), s.mrs()
	m, err := st.Get(ctx, rp.ID, num(r, "n"))
	if s.mrFail(w, r, err) {
		return
	}
	if m.State == "pending_review" && !repo.Can(u, rp, repo.Write) {
		s.NotFound(w, r) // moderation queue: hidden from everyone but writers
		return
	}
	cs, err := st.Comments(ctx, m.ID)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	issuesURL := ""
	if rp.IssuesEnabled {
		issuesURL = repoURL(rp, "/issues")
	}
	views := make([]mrCommentView, len(cs))
	for i, c := range cs {
		views[i] = mrCommentView{c, issue.RenderMarkdownIn(c.Body, issuesURL)}
	}
	approvers, err := st.Approvers(ctx, m.ID)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	pipe, err := st.Pipeline(ctx, rp.ID, m.IID)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	g := s.Repos.Git(rp)
	// Open MRs diff against the merge base with the current target; closed/merged ones against the recorded base.
	base := m.BaseSHA
	var conflicts []string
	targetGone := false
	if m.State == "open" {
		tip, terr := g.ResolveRef(ctx, "refs/heads/"+m.TargetBranch)
		if terr != nil {
			targetGone = true
		} else {
			if b, err := g.MergeBase(ctx, tip, m.HeadSHA); err == nil {
				base = b
			}
			if _, conflicts, err = g.MergeTree(ctx, tip, m.HeadSHA); err != nil {
				conflicts = nil
			}
		}
	}
	tab := r.URL.Query().Get("tab")
	if tab != "commits" && tab != "files" {
		tab = ""
	}
	live := u != nil && rp.MergeRequestsEnabled && !rp.Archived
	canWrite := live && repo.Can(u, rp, repo.Write)
	d := map[string]any{"Repo": rp, "MR": m, "Tab": tab, "Base": mrURL(rp, "/"+strconv.FormatInt(m.IID, 10)),
		"HTML": issue.RenderMarkdownIn(m.Description, issuesURL), "Comments": views, "Approvers": approvers, "Pipeline": pipe,
		"Conflicts": conflicts, "TargetGone": targetGone, "CanComment": live, "CanWrite": canWrite,
		"CanApprove": canWrite && m.State == "open" && !(m.AuthorID != nil && *m.AuthorID == u.ID),
		"CanClose":   live && (canWrite || (m.AuthorID != nil && *m.AuthorID == u.ID)),
		"Strategy":   rp.MRMergeStrategy, "CanDeleteSource": m.SourceBranch != "" && m.SourceBranch != rp.DefaultBranch,
		"IsAdmin": u != nil && repo.Can(u, rp, repo.Admin), "Anon": m.Anonymous(), "CloneURL": s.Opts.BaseURL + "/" + rp.Owner + "/" + rp.Name + ".git",
		"CanModerate": canWrite && m.State == "pending_review", "CanRun": canWrite && m.Source == "anonymous" && m.State == "open"}
	switch tab {
	case "commits":
		commits, err := commitsSince(r, g, base, m.HeadSHA)
		if err != nil {
			s.Fail(w, r, err)
			return
		}
		d["Commits"], d["CommitsCapped"] = commits, len(commits) == maxCommitsShown
	case "files":
		if d["Files"], err = s.mrFiles(r, g, base, m.HeadSHA, views); err != nil {
			s.Fail(w, r, err)
			return
		}
		d["MaxLines"] = git.MaxDiffLines
	}
	s.Render(w, r, 200, "mr", Page{Title: m.Title + " · " + rp.Owner + "/" + rp.Name, Data: d})
}

// mrFiles builds the unified diff of base..head with inline comments attached to their lines.
func (s *Server) mrFiles(r *http.Request, g git.Repo, base, head string, comments []mrCommentView) ([]mrFile, error) {
	if base == "" {
		base = "4b825dc642cb6eb9a060e54bf8d69288fbee4904" // the empty tree: unrelated histories show everything as added
	}
	fs, err := g.Diff(r.Context(), base, head)
	if err != nil {
		return nil, err
	}
	type key struct {
		path, side string
		line       int
	}
	at := map[key][]mrCommentView{}
	for _, c := range comments {
		if c.Kind == "comment" && c.Path != "" {
			k := key{c.Path, c.Side, c.Line}
			at[k] = append(at[k], c)
		}
	}
	out := make([]mrFile, len(fs))
	for i, f := range fs {
		p := f.NewPath
		if f.Status == "deleted" {
			p = f.OldPath
		}
		out[i] = mrFile{FileDiff: f, Path: p}
		for _, h := range f.Hunks {
			hv := mrHunk{Header: h.Header}
			for _, l := range h.Lines {
				ml := mrLine{DiffLine: l, Path: p, Side: "new", N: l.New}
				if l.Kind == '-' {
					ml.Side, ml.N = "old", l.Old
				}
				ml.Comments = at[key{p, ml.Side, ml.N}]
				hv.Lines = append(hv.Lines, ml)
			}
			out[i].HunkViews = append(out[i].HunkViews, hv)
		}
	}
	return out, nil
}

func (s *Server) mrComment(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	line, _ := strconv.Atoi(r.PostFormValue("line"))
	s.mrBack(w, r, rp, s.mrs().Comment(r.Context(), u, rp, num(r, "n"), mr.CommentIn{
		Body: r.PostFormValue("body"), Path: r.PostFormValue("path"), Side: r.PostFormValue("side"), Line: line}))
}

func (s *Server) mrApprove(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	s.mrBack(w, r, rp, s.mrs().Approve(r.Context(), u, rp, num(r, "n"), r.PostFormValue("op") != "withdraw"))
}

func (s *Server) mrState(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	s.mrBack(w, r, rp, s.mrs().SetClosed(r.Context(), u, rp, num(r, "n"), r.PostFormValue("state") == "closed"))
}

func (s *Server) mrMerge(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	s.mrBack(w, r, rp, s.mrs().Merge(r.Context(), u, rp, num(r, "n"), mr.MergeOpts{
		Strategy: r.PostFormValue("strategy"), DeleteSource: r.PostFormValue("delete_source") != ""}))
}
