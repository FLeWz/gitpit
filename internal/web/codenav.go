package web

import (
	"bytes"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"gitpit/internal/auth"
	"gitpit/internal/codenav"
	"gitpit/internal/repo"
)

// codenavRoutes: /codenav (side-panel fragment) and /search (code search page).
func (s *Server) codenavRoutes() {
	s.RepoMux.HandleFunc("GET /codenav", s.codenavPanel)
	s.RepoMux.HandleFunc("GET /search", s.searchPage)
}

type lineView struct {
	N    int
	Text template.HTML
	URL  string
}
type hitView struct {
	Path, URL string
	Lines     []lineView
}

func blobURL(base, ref, p string, line int) string {
	u := base + "/blob/" + escPath(ref) + "/" + escPath(p)
	if line > 0 {
		u += "#L" + strconv.Itoa(line)
	}
	return u
}

// highlight HTML-escapes text and wraps case-insensitive occurrences of q in <mark>.
func highlight(text, q string) template.HTML {
	lt, lq := strings.ToLower(text), strings.ToLower(q)
	if q == "" || len(lt) != len(text) || len(lq) != len(q) { // unicode case change shifts offsets: skip marks
		return template.HTML(template.HTMLEscapeString(text))
	}
	var b strings.Builder
	for {
		i := strings.Index(lt, lq)
		if i < 0 {
			break
		}
		b.WriteString(template.HTMLEscapeString(text[:i]) + "<mark>" + template.HTMLEscapeString(text[i:i+len(q)]) + "</mark>")
		text, lt = text[i+len(q):], lt[i+len(q):]
	}
	b.WriteString(template.HTMLEscapeString(text))
	return template.HTML(b.String())
}

func hitViews(base, ref string, in []codenav.FileHits, q string) []hitView {
	out := make([]hitView, len(in))
	for i, f := range in {
		out[i] = hitView{Path: f.Path, URL: blobURL(base, ref, f.Path, 0)}
		for _, l := range f.Lines {
			out[i].Lines = append(out[i].Lines, lineView{l.N, highlight(l.Text, q), blobURL(base, ref, f.Path, l.N)})
		}
	}
	return out
}

// indexedCommit resolves ?ref= (default branch) and returns its sha plus index status
// (queued/indexing = still working; "" = empty repo or unknown ref).
func (s *Server) indexedCommit(r *http.Request, rp *repo.Repo) (ref, sha, status string, err error) {
	ref = r.URL.Query().Get("ref")
	if ref == "" {
		ref = rp.DefaultBranch
	}
	if sha, err = s.Repos.Git(rp).ResolveRef(r.Context(), ref); err != nil {
		return ref, "", "", nil
	}
	status, err = s.Codenav.Ensure(r.Context(), rp.ID, sha)
	return
}

func (s *Server) codenavPanel(w http.ResponseWriter, r *http.Request) {
	rp, q := RepoFrom(r), r.URL.Query()
	name, file := q.Get("name"), q.Get("path")
	line, _ := strconv.Atoi(q.Get("line"))
	page, _ := strconv.Atoi(q.Get("page"))
	if name == "" || len(name) > 200 {
		s.NotFound(w, r)
		return
	}
	ref, sha, status, err := s.indexedCommit(r, rp)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	if sha == "" {
		s.NotFound(w, r)
		return
	}
	base := "/" + rp.Owner + "/" + rp.Name
	d := map[string]any{"Name": name, "Status": status}
	if status == "done" {
		// unsupported language: no symbol table to trust, fall back to plain text search
		d["Fallback"] = file != "" && codenav.Detect(file) == ""
		var refs []codenav.FileHits
		var more bool
		if d["Fallback"].(bool) {
			refs, more, _, err = s.Codenav.Search(r.Context(), rp.ID, sha, name, page)
		} else {
			var defs []codenav.Def
			if defs, err = s.Codenav.Definitions(r.Context(), rp.ID, sha, name, file, line); err == nil {
				type dv struct{ Path, URL, Kind string }
				var dvs []dv
				for _, x := range defs {
					dvs = append(dvs, dv{x.Path + ":" + strconv.Itoa(x.Line), blobURL(base, ref, x.Path, x.Line), x.Kind})
				}
				d["Defs"] = dvs
				refs, more, err = s.Codenav.References(r.Context(), rp.ID, sha, name, page)
			}
		}
		if err != nil {
			s.Fail(w, r, err)
			return
		}
		d["Refs"] = hitViews(base, ref, refs, name)
		if more {
			nq := url.Values{"ref": {ref}, "name": {name}, "path": {file}, "line": {q.Get("line")}, "page": {strconv.Itoa(max(page, 1) + 1)}}
			d["More"] = base + "/codenav?" + nq.Encode()
		}
	}
	var buf bytes.Buffer
	if err := s.pages["codenav_panel"].ExecuteTemplate(&buf, "panel", d); err != nil {
		s.Fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	buf.WriteTo(w)
}

func (s *Server) searchPage(w http.ResponseWriter, r *http.Request) {
	rp := RepoFrom(r)
	qs := strings.TrimSpace(r.URL.Query().Get("q"))
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	ref, sha, status, err := s.indexedCommit(r, rp)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	base := "/" + rp.Owner + "/" + rp.Name
	d := map[string]any{"Repo": rp, "Base": base, "Nav": "search", "RefURL": escPath(ref), "Ref": ref, "Q": qs, "Status": status,
		"CanAdmin": repo.Can(auth.UserFrom(r.Context()), rp, repo.Admin)}
	if status == "done" && qs != "" {
		hits, more, ok, err := s.Codenav.Search(r.Context(), rp.ID, sha, qs, page)
		if err == nil {
			var syms []codenav.SymbolHit
			if syms, err = s.Codenav.SymbolSearch(r.Context(), rp.ID, sha, qs); err == nil {
				type sv struct{ Name, Kind, Path, URL string }
				var svs []sv
				for _, h := range syms {
					svs = append(svs, sv{h.Name, h.Kind, h.Path + ":" + strconv.Itoa(h.Line), blobURL(base, ref, h.Path, h.Line)})
				}
				d["Symbols"] = svs
			}
		}
		if err != nil {
			s.Fail(w, r, err)
			return
		}
		d["TooShort"] = !ok
		d["Hits"] = hitViews(base, ref, hits, strings.Fields(qs + " ")[0])
		if more {
			d["More"] = base + "/search?" + url.Values{"q": {qs}, "ref": {ref}, "page": {strconv.Itoa(max(page, 1) + 1)}}.Encode()
		}
	}
	s.Render(w, r, 200, "search", Page{Title: "Search · " + rp.Owner + "/" + rp.Name, Data: d})
}
