package web

import (
	"bytes"
	"html/template"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"gitpit/internal/auth"
	"gitpit/internal/codenav"
	"gitpit/internal/repo"
)

// codenavRoutes: /codenav (side-panel fragment) and /search (code + symbol search page).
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

// blobURL links a file (optionally a line); sym keeps the symbol panel open on the target page.
func blobURL(base, ref, p string, line int, sym ...string) string {
	u := base + "/blob/" + escPath(ref) + "/" + escPath(p)
	if len(sym) > 0 {
		u += "?sym=" + url.QueryEscape(sym[0])
	}
	if line > 0 {
		u += "#L" + strconv.Itoa(line)
	}
	return u
}

// symLink is the clickable symbol anchor in blob view (a real link: focusable, works without JS).
func symLink(name string) string {
	e := template.HTMLEscapeString(name)
	return `<a class="sym" href="?sym=` + url.QueryEscape(name) + `" data-sym="` + e + `">` + e + `</a>`
}

// kindIcon maps a symbol kind to an Octicon name.
func kindIcon(kind string) string {
	switch kind {
	case "class", "type":
		return "typography"
	case "interface":
		return "north-star"
	case "module":
		return "package"
	}
	return "code"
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

// snippetHTML syntax-highlights one source line (chroma) with the whole-word symbol in <mark>;
// falls back to a plain substring mark when the lexer does not tag name as an identifier.
func snippetHTML(file, text, name string) template.HTML {
	h := string(renderBlob([]string{text}, lexerFor(file), map[string]bool{name: true})[0])
	a := symLink(name)
	if !strings.Contains(h, a) {
		return highlight(text, name)
	}
	return template.HTML(strings.ReplaceAll(h, a, "<mark>"+template.HTMLEscapeString(name)+"</mark>"))
}

// hitViews builds file groups; sym != "" syntax-highlights lines and keeps the symbol panel open on click.
func hitViews(base, ref string, in []codenav.FileHits, q, sym string) []hitView {
	out := make([]hitView, len(in))
	for i, f := range in {
		out[i] = hitView{Path: f.Path, URL: blobURL(base, ref, f.Path, 0)}
		for _, l := range f.Lines {
			lv := lineView{l.N, highlight(l.Text, q), blobURL(base, ref, f.Path, l.N)}
			if sym != "" {
				lv.Text, lv.URL = snippetHTML(f.Path, l.Text, sym), blobURL(base, ref, f.Path, l.N, sym)
			}
			out[i].Lines = append(out[i].Lines, lv)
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
	d := map[string]any{"Name": name, "Status": status, "Tab": "defs", "Kind": "",
		"SearchURL": base + "/search?" + url.Values{"q": {name}, "ref": {ref}}.Encode()}
	if status == "done" {
		// unsupported language: no symbol table to trust, fall back to plain text search
		fallback := file != "" && codenav.Detect(file) == ""
		d["Fallback"] = fallback
		var refs []codenav.FileHits
		var more bool
		if fallback {
			d["Tab"] = "refs"
			refs, more, _, err = s.Codenav.Search(r.Context(), rp.ID, sha, name, page)
		} else {
			var defs []codenav.Def
			if defs, err = s.Codenav.Definitions(r.Context(), rp.ID, sha, name, file, line); err == nil {
				type dv struct {
					Path, URL, Kind string
					Line            int
					Code            template.HTML
				}
				var dvs []dv
				for _, x := range defs {
					dvs = append(dvs, dv{x.Path, blobURL(base, ref, x.Path, x.Line, name), x.Kind, x.Line, snippetHTML(x.Path, x.Snippet, name)})
					if d["Kind"] == "" {
						d["Kind"] = x.Kind
					}
				}
				d["Defs"], d["DefCount"] = dvs, len(dvs)
				var n int
				if n, err = s.Codenav.ReferenceCount(r.Context(), rp.ID, sha, name); err == nil {
					d["RefCount"], d["Total"] = n, n+len(dvs)
					if len(dvs) == 0 && n > 0 {
						d["Tab"] = "refs"
					}
					refs, more, err = s.Codenav.References(r.Context(), rp.ID, sha, name, page)
				}
			}
		}
		if err != nil {
			s.Fail(w, r, err)
			return
		}
		d["Refs"] = hitViews(base, ref, refs, name, name)
		if more {
			nq := url.Values{"ref": {ref}, "name": {name}, "path": {file}, "line": {q.Get("line")}, "part": {"refs"}, "page": {strconv.Itoa(max(page, 1) + 1)}}
			d["More"] = base + "/codenav?" + nq.Encode()
		}
	}
	tpl := "panel"
	if q.Get("part") == "refs" { // "Load more": only the next groups
		tpl = "refs"
	}
	var buf bytes.Buffer
	if err := s.pages["codenav_panel"].ExecuteTemplate(&buf, tpl, d); err != nil {
		s.Fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	buf.WriteTo(w)
}

type facet struct {
	Label, URL string
	N          int
	On         bool
}

// facets lists counts as filter links, biggest first; clicking the active one clears the filter.
func facets[K ~string](counts map[K]int, active K, label func(K) string, link func(K) string) []facet {
	var out []facet
	for k, n := range counts {
		if k == "" || n == 0 {
			continue
		}
		f := facet{Label: label(k), N: n, On: k == active}
		if f.On {
			f.URL = link("")
		} else {
			f.URL = link(k)
		}
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].N != out[j].N {
			return out[i].N > out[j].N
		}
		return out[i].Label < out[j].Label
	})
	return out
}

func (s *Server) searchPage(w http.ResponseWriter, r *http.Request) {
	rp, uq := RepoFrom(r), r.URL.Query()
	term, typ := strings.TrimSpace(uq.Get("q")), uq.Get("type")
	if rest, ok := strings.CutPrefix(term, "sym:"); ok { // sym:name = symbol search
		term, typ = strings.TrimSpace(rest), "symbols"
	}
	if typ != "symbols" {
		typ = "code"
	}
	kind, lang := uq.Get("kind"), codenav.Language(uq.Get("lang"))
	page, _ := strconv.Atoi(uq.Get("page"))
	ref, sha, status, err := s.indexedCommit(r, rp)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	base := "/" + rp.Owner + "/" + rp.Name
	link := func(t, k string, l codenav.Language, p int) string {
		v := url.Values{"q": {term}, "ref": {ref}, "type": {t}}
		if k != "" {
			v.Set("kind", k)
		}
		if l != "" {
			v.Set("lang", string(l))
		}
		if p > 1 {
			v.Set("page", strconv.Itoa(p))
		}
		return base + "/search?" + v.Encode()
	}
	d := map[string]any{"Repo": rp, "Base": base, "Nav": "search", "RefURL": escPath(ref), "Ref": ref, "Q": term, "Status": status, "Type": typ,
		"CodeTab": link("code", "", "", 1), "SymTab": link("symbols", "", "", 1),
		"CanAdmin": repo.Can(auth.UserFrom(r.Context()), rp, repo.Admin)}
	if status == "done" && term != "" {
		d["TooShort"] = len(term) < 3
		var sp codenav.SymbolPage
		var code []codenav.FileHits
		var more bool
		if sp, err = s.Codenav.SymbolSearchPage(r.Context(), rp.ID, sha, term, kind, lang, page); err == nil {
			var n int
			if n, err = s.Codenav.CodeCount(r.Context(), rp.ID, sha, term); err == nil {
				d["CodeCount"] = n
			}
		}
		if err == nil && typ == "code" {
			code, more, _, err = s.Codenav.Search(r.Context(), rp.ID, sha, term, page)
		}
		if err != nil {
			s.Fail(w, r, err)
			return
		}
		if typ == "symbols" {
			d["SymCount"] = sp.Total
		} else if kind != "" || lang != "" { // tab count ignores filters of the other tab
			if sp, err = s.Codenav.SymbolSearchPage(r.Context(), rp.ID, sha, term, "", "", 1); err != nil {
				s.Fail(w, r, err)
				return
			}
			d["SymCount"] = sp.Total
		} else {
			d["SymCount"] = sp.Total
		}
		type sv struct {
			Name                  template.HTML
			Kind, Path, URL, Lang string
			Line                  int
		}
		var svs []sv
		if typ == "symbols" {
			for _, h := range sp.Hits {
				svs = append(svs, sv{highlight(h.Name, term), h.Kind, h.Path, blobURL(base, ref, h.Path, h.Line), codenav.DisplayName(codenav.Detect(h.Path)), h.Line})
			}
			d["Kinds"] = facets(sp.Kinds, kind, func(k string) string { return k }, func(k string) string { return link("symbols", k, lang, 1) })
			d["Langs"] = facets(sp.Langs, lang, codenav.DisplayName, func(l codenav.Language) string { return link("symbols", kind, l, 1) })
			d["Filtered"] = kind != "" || lang != ""
			d["ClearURL"] = link("symbols", "", "", 1)
		}
		d["Symbols"], d["Hits"] = svs, hitViews(base, ref, code, strings.Fields(term + " ")[0], "")
		if more || sp.More && typ == "symbols" {
			d["More"] = link(typ, kind, lang, max(page, 1)+1)
		}
		if page > 1 {
			d["Prev"] = link(typ, kind, lang, page-1)
		}
	}
	s.Render(w, r, 200, "search", Page{Title: "Search · " + rp.Owner + "/" + rp.Name, Data: d})
}
