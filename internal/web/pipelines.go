package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"gitpit/internal/ci"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

// CI pages: pipelines list/detail, job page with live log (SSE), manual run, lint.
// Settings (variables, runners) are in ci_settings.go.

var streamEvery = time.Second // SSE poll interval (tests shorten it)

// ciFuncs are template helpers; ciStatus feeds the badge in the shared repohead template.
func (s *Server) ciFuncs() template.FuncMap {
	return template.FuncMap{"join": strings.Join, "ciStatus": s.ciStatus, "icon": icon, "kindIcon": kindIcon, "ciIcon": ciIcon, "initial": initial, "ago": ago, "humanBytes": humanBytes}
}

// ciStatus is the latest default-branch pipeline status of a *repo.Repo ("" if none/unknown).
func (s *Server) ciStatus(v any) string {
	rp, ok := v.(*repo.Repo)
	if !ok || s.CI == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	st, _ := s.CI.LatestStatus(ctx, rp.ID, rp.DefaultBranch)
	return st
}

// ciDone: the job will not produce more log without user action.
func ciDone(status string) bool {
	switch status {
	case ci.Success, ci.Failed, ci.Canceled, ci.Skipped, ci.Manual:
		return true
	}
	return false
}

type ciHandler func(http.ResponseWriter, *http.Request, *user.User, *repo.Repo)

// ciH gates a RepoMux handler: CI not wired -> 404, then the repo permission.
func (s *Server) ciH(a repo.Action, h ciHandler) http.HandlerFunc {
	return s.RequireRepo(a, func(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
		if s.CI == nil {
			s.NotFound(w, r)
			return
		}
		h(w, r, u, rp)
	})
}

func (s *Server) pipelineRoutes() {
	m := s.RepoMux
	m.HandleFunc("GET /pipelines", s.ciH(repo.Read, s.pipelineList))
	m.HandleFunc("GET /pipelines/new", s.ciH(repo.Write, s.pipelineNewForm))
	m.HandleFunc("POST /pipelines", s.ciH(repo.Write, s.pipelineRun))
	m.HandleFunc("GET /pipelines/{id}", s.ciH(repo.Read, s.pipelinePage))
	m.HandleFunc("POST /pipelines/{id}/retry", s.ciH(repo.Write, s.pipelineAction))
	m.HandleFunc("POST /pipelines/{id}/cancel", s.ciH(repo.Write, s.pipelineAction))
	m.HandleFunc("GET /jobs/{id}", s.ciH(repo.Read, s.jobPage))
	m.HandleFunc("GET /jobs/{id}/log", s.ciH(repo.Read, s.jobLog))
	m.HandleFunc("GET /jobs/{id}/log/stream", s.ciH(repo.Read, s.jobStream))
	m.HandleFunc("GET /jobs/{id}/artifacts", s.ciH(repo.Read, s.jobArtifacts))
	m.HandleFunc("POST /jobs/{id}/retry", s.ciH(repo.Write, s.jobAction))
	m.HandleFunc("POST /jobs/{id}/cancel", s.ciH(repo.Write, s.jobAction))
	m.HandleFunc("POST /jobs/{id}/play", s.ciH(repo.Write, s.jobAction))
	m.HandleFunc("GET /ci/lint", s.ciH(repo.Read, s.lintPage))
	m.HandleFunc("POST /ci/lint", s.ciH(repo.Read, s.lintRun))
	s.ciSettingsRoutes()
}

// ciFail maps ci errors to pages; false if err was nil.
func (s *Server) ciFail(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, ci.ErrNotFound):
		s.NotFound(w, r)
	case errors.Is(err, ci.ErrInvalid), errors.Is(err, ci.ErrNoPipeline):
		s.Render(w, r, http.StatusUnprocessableEntity, "error", Page{Title: "Invalid input", Error: ciMsg(err)})
	default:
		s.Fail(w, r, err)
	}
	return true
}

func ciMsg(err error) string { return strings.TrimPrefix(err.Error(), "ci: invalid input: ") }

func pipesURL(rp *repo.Repo, suffix string) string { return repoURL(rp, "/pipelines"+suffix) }
func jobURL(rp *repo.Repo, id int64, suffix string) string {
	return repoURL(rp, "/jobs/"+strconv.FormatInt(id, 10)+suffix)
}

func (s *Server) pipelineList(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(page, 1)
	ps, total, err := s.CI.ListPipelines(r.Context(), rp.ID, page)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	s.Render(w, r, 200, "pipelines", Page{Title: "Pipelines · " + rp.Owner + "/" + rp.Name, Data: map[string]any{
		"Repo": rp, "Pipelines": ps, "Total": total, "Page": page, "CanRun": repo.Can(u, rp, repo.Write), "Doc": ciDocHTML(),
		"PrevURL": pipesURL(rp, "?page="+strconv.Itoa(page-1)), "NextURL": pipesURL(rp, "?page="+strconv.Itoa(page+1)),
		"HasNext": page*ci.PageSize < total}})
}

type stageView struct {
	Name string
	Jobs []*ci.JobRun
}

func (s *Server) pipelinePage(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	p, err := s.CI.GetPipeline(r.Context(), rp.ID, num(r, "id"))
	if s.ciFail(w, r, err) {
		return
	}
	var stages []stageView // jobs arrive ordered by stage_idx
	lastIdx := -1
	for _, j := range p.Jobs {
		if j.StageIdx != lastIdx || len(stages) == 0 {
			stages = append(stages, stageView{Name: j.Stage})
			lastIdx = j.StageIdx
		}
		stages[len(stages)-1].Jobs = append(stages[len(stages)-1].Jobs, j)
	}
	canWrite := repo.Can(u, rp, repo.Write)
	active, failed := false, false
	for _, j := range p.Jobs {
		active = active || j.Status == ci.Created || j.Status == ci.Pending || j.Status == ci.Running
		failed = failed || j.Status == ci.Failed || j.Status == ci.Canceled
	}
	s.Render(w, r, 200, "pipeline", Page{Title: fmt.Sprintf("Pipeline #%d · %s/%s", p.ID, rp.Owner, rp.Name), Data: map[string]any{
		"Repo": rp, "P": p, "Stages": stages, "CanWrite": canWrite, "CanCancel": canWrite && active, "CanRetry": canWrite && failed,
		"Short": refShort(p.Ref), "ShortSHA": p.SHA[:min(8, len(p.SHA))]}})
}

func refShort(ref string) string {
	ref = strings.TrimPrefix(ref, "refs/heads/")
	return strings.TrimPrefix(ref, "refs/tags/")
}

func (s *Server) pipelineAction(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	p, err := s.CI.GetPipeline(r.Context(), rp.ID, num(r, "id"))
	if s.ciFail(w, r, err) {
		return
	}
	if strings.HasSuffix(r.URL.Path, "/cancel") {
		err = s.CI.CancelPipeline(r.Context(), p.ID)
	} else {
		err = s.CI.RetryPipeline(r.Context(), p.ID)
	}
	if s.ciFail(w, r, err) {
		return
	}
	http.Redirect(w, r, pipesURL(rp, "/"+strconv.FormatInt(p.ID, 10)), http.StatusSeeOther)
}

// ---- manual run

func (s *Server) pipelineNewForm(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	s.pipelineNewRender(w, r, rp, 200, Page{}, "", "")
}

func (s *Server) pipelineNewRender(w http.ResponseWriter, r *http.Request, rp *repo.Repo, status int, p Page, ref, vars string) {
	refs, err := s.Repos.Git(rp).Refs(r.Context())
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	if ref == "" {
		ref = rp.DefaultBranch
	}
	p.Title = "Run pipeline · " + rp.Owner + "/" + rp.Name
	p.Data = map[string]any{"Repo": rp, "Refs": refs, "Ref": ref, "Vars": vars}
	s.Render(w, r, status, "pipeline_new", p)
}

func (s *Server) pipelineRun(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	ref, raw := r.PostFormValue("ref"), r.PostFormValue("vars")
	vars := map[string]string{}
	for _, l := range strings.Split(raw, "\n") {
		if l = strings.TrimSpace(l); l == "" {
			continue
		}
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			s.pipelineNewRender(w, r, rp, http.StatusUnprocessableEntity, Page{Error: "Variables must be written KEY=value, one per line."}, ref, raw)
			return
		}
		vars[strings.TrimSpace(k)] = v
	}
	p, err := s.CI.RunManual(r.Context(), rp, ref, vars, u)
	if errors.Is(err, ci.ErrInvalid) || errors.Is(err, ci.ErrNoPipeline) {
		s.pipelineNewRender(w, r, rp, http.StatusUnprocessableEntity, Page{Error: ciMsg(err)}, ref, raw)
		return
	}
	if s.ciFail(w, r, err) {
		return
	}
	http.Redirect(w, r, pipesURL(rp, "/"+strconv.FormatInt(p.ID, 10)), http.StatusSeeOther)
}

// ---- jobs

func (s *Server) ciJob(w http.ResponseWriter, r *http.Request, rp *repo.Repo) *ci.JobRun {
	j, err := s.CI.GetJob(r.Context(), rp.ID, num(r, "id"))
	if s.ciFail(w, r, err) {
		return nil
	}
	return j
}

func (s *Server) jobPage(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	j := s.ciJob(w, r, rp)
	if j == nil {
		return
	}
	_, hasArt := s.CI.ArtifactFile(j.ID)
	canWrite := repo.Can(u, rp, repo.Write)
	s.Render(w, r, 200, "job", Page{Title: fmt.Sprintf("%s · job #%d · %s/%s", j.Name, j.ID, rp.Owner, rp.Name), Data: map[string]any{
		"Repo": rp, "J": j, "HasArtifacts": hasArt, "Live": !ciDone(j.Status), "Base": jobURL(rp, j.ID, ""),
		"CanPlay": canWrite && j.Status == ci.Manual, "CanCancel": canWrite && (j.Status == ci.Created || j.Status == ci.Pending || j.Status == ci.Running || j.Status == ci.Manual),
		"CanRetry": canWrite && (j.Status == ci.Failed || j.Status == ci.Canceled || j.Status == ci.Success)}})
}

func (s *Server) jobAction(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	j := s.ciJob(w, r, rp)
	if j == nil {
		return
	}
	var err error
	switch {
	case strings.HasSuffix(r.URL.Path, "/cancel"):
		err = s.CI.CancelJob(r.Context(), j.ID)
	case strings.HasSuffix(r.URL.Path, "/play"):
		err = s.CI.PlayManualJob(r.Context(), j.ID)
	default:
		err = s.CI.RetryJob(r.Context(), j.ID)
	}
	if s.ciFail(w, r, err) {
		return
	}
	http.Redirect(w, r, jobURL(rp, j.ID, ""), http.StatusSeeOther)
}

// jobLog serves the whole raw log (already secret-masked) as plain text.
func (s *Server) jobLog(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	j := s.ciJob(w, r, rp)
	if j == nil {
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	f, err := os.Open(s.CI.LogPath(j.ID))
	if err != nil { // no log yet
		return
	}
	defer f.Close()
	io.Copy(w, f)
}

func (s *Server) jobArtifacts(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	j := s.ciJob(w, r, rp)
	if j == nil {
		return
	}
	p, ok := s.CI.ArtifactFile(j.ID)
	if !ok {
		s.NotFound(w, r)
		return
	}
	f, err := os.Open(p)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	defer f.Close()
	st, _ := f.Stat()
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="artifacts-%d.zip"`, j.ID))
	http.ServeContent(w, r, "artifacts.zip", st.ModTime(), f)
}

// jobStream tails the job log as server-sent events: "log" events carry rendered HTML lines and
// the byte offset after them as id (EventSource sends it back as Last-Event-ID on reconnect);
// "done" ends the stream once the job needs no more log.
func (s *Server) jobStream(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	j := s.ciJob(w, r, rp)
	if j == nil {
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		s.Fail(w, r, errors.New("response writer cannot flush"))
		return
	}
	off, _ := strconv.ParseInt(cmpFirst(r.Header.Get("Last-Event-ID"), r.URL.Query().Get("offset")), 10, 64)
	off = max(off, 0)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	fl.Flush()

	const chunk = 64 << 10
	lr := s.CI.LogReader(j.ID)
	var st ansiState
	tick := time.NewTicker(streamEvery)
	defer tick.Stop()
	for idle := 0; ; idle++ {
		cur, err := s.CI.GetJob(r.Context(), rp.ID, j.ID)
		if err != nil {
			return
		}
		done := ciDone(cur.Status) // sampled before reading: everything written before it finished is read below
		for {
			b, err := lr.ReadFrom(off, chunk)
			if err != nil || len(b) == 0 {
				break
			}
			n := bytes.LastIndexByte(b, '\n') + 1
			if n == 0 {
				if !done && len(b) < chunk {
					break // wait for the rest of the line
				}
				n = len(b)
			}
			off += int64(n)
			fmt.Fprintf(w, "id: %d\nevent: log\ndata: %s\n\n", off, st.render(string(b[:n])))
			fl.Flush()
			idle = 0
		}
		if done {
			fmt.Fprint(w, "event: done\ndata: end\n\n")
			fl.Flush()
			return
		}
		if idle%15 == 14 {
			fmt.Fprint(w, ": keepalive\n\n")
			fl.Flush()
		}
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
		}
	}
}

func cmpFirst(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// ---- lint

const ciFile = ".gitpit-ci.yml"

// defaultBranchFile reads a file (<= 1 MiB) from the default branch; used for the lint source and includes.
func (s *Server) defaultBranchFile(ctx context.Context, rp *repo.Repo, path string) ([]byte, error) {
	rc, size, _, err := s.Repos.Git(rp).Blob(ctx, rp.DefaultBranch, path)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	if size > 1<<20 {
		return nil, fmt.Errorf("%s is larger than 1 MiB", path)
	}
	return io.ReadAll(rc)
}

func (s *Server) lintRender(w http.ResponseWriter, r *http.Request, rp *repo.Repo, status int, p Page, text string, errs []string, ran bool) {
	p.Title = "CI lint · " + rp.Owner + "/" + rp.Name
	p.Data = map[string]any{"Repo": rp, "Text": text, "Errors": errs, "Ran": ran, "File": ciFile}
	s.Render(w, r, status, "ci_lint", p)
}

func (s *Server) lintPage(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	b, _ := s.defaultBranchFile(r.Context(), rp, ciFile) // nothing to prefill when absent
	s.lintRender(w, r, rp, 200, Page{}, string(b), nil, false)
}

func (s *Server) lintRun(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	ctx := r.Context()
	text := r.PostFormValue("text")
	if len(text) > 1<<20 {
		s.lintRender(w, r, rp, http.StatusUnprocessableEntity, Page{Error: "The config is larger than 1 MiB."}, "", nil, false)
		return
	}
	if r.PostFormValue("source") == "repo" {
		b, err := s.defaultBranchFile(ctx, rp, ciFile)
		if err != nil {
			s.lintRender(w, r, rp, http.StatusUnprocessableEntity, Page{Error: "No " + ciFile + " on the default branch."}, text, nil, false)
			return
		}
		text = string(b)
	}
	var msgs []string
	for _, e := range ci.Lint([]byte(text), func(p string) ([]byte, error) { return s.defaultBranchFile(ctx, rp, p) }) {
		msgs = append(msgs, e.Error())
	}
	s.lintRender(w, r, rp, 200, Page{}, text, msgs, true)
}

// initial is the upper-cased first letter of a name (initials avatar).
func initial(s string) string {
	for _, r := range s {
		return strings.ToUpper(string(r))
	}
	return "?"
}

// ago renders a coarse "3 days ago" for list rows (full timestamp goes in a title).
func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d minutes ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d hours ago", int(d.Hours()))
	case d < 60*24*time.Hour:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
	return t.Format("on 2 Jan 2006")
}

// ciIcon is the Octicon + colour for a pipeline/job status.
func ciIcon(status string) template.HTML {
	ic, c := "circle", "muted"
	switch status {
	case "success":
		ic, c = "check-circle-fill", "success"
	case "failed":
		ic, c = "x-circle-fill", "danger"
	case "running":
		ic, c = "dot-fill", "attention"
	case "pending":
		ic, c = "clock", "attention"
	case "canceled":
		ic = "stop"
	case "skipped":
		ic = "skip"
	case "manual":
		ic, c = "play", "accent"
	}
	return template.HTML(`<span class="color-fg-`+c+`" title="`+template.HTMLEscapeString(status)+`">`) + icon(ic) + "</span>"
}
