package web

import (
	"bytes"
	"html/template"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/alecthomas/chroma/v2"
	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"

	"gitpit/internal/codenav"
)

var imageTypes = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp", ".ico": "image/x-icon"}

// lexerFor returns the chroma lexer name for a file, "" if unknown.
func lexerFor(file string) string {
	if l := lexers.Match(file); l != nil {
		return l.Config().Name
	}
	return ""
}

func tokenClass(t chroma.TokenType) string {
	if c := chroma.StandardTypes[t]; c != "" {
		return c
	}
	if c := chroma.StandardTypes[t.SubCategory()]; c != "" {
		return c
	}
	return chroma.StandardTypes[t.Category()]
}

// renderBlob is THE place file content becomes HTML, one entry per line.
// CODE-NAV HOOK: symbols (nil today) is the set of identifier names known for this repo+commit;
// Name-category tokens found in it are wrapped in <a class="sym" data-sym="NAME">. The code
// navigation agent fills the map in blob() and may extend the wrapping here.
func renderBlob(lines []string, lang string, symbols map[string]bool) []template.HTML {
	out := make([]template.HTML, len(lines))
	var lex chroma.Lexer
	if lang != "" {
		lex = lexers.Get(lang)
	}
	if lex == nil {
		for i, l := range lines {
			out[i] = template.HTML(template.HTMLEscapeString(l))
		}
		return out
	}
	text := strings.Join(lines, "\n")
	it, err := chroma.Coalesce(lex).Tokenise(nil, text)
	if err != nil {
		for i, l := range lines {
			out[i] = template.HTML(template.HTMLEscapeString(l))
		}
		return out
	}
	for i, toks := range chroma.SplitTokensIntoLines(it.Tokens()) {
		if i >= len(out) {
			break
		}
		var b strings.Builder
		for _, t := range toks {
			v := strings.TrimRight(t.Value, "\n")
			if v == "" {
				continue
			}
			ev := template.HTMLEscapeString(v)
			if symbols[v] && t.Type.InCategory(chroma.Name) {
				ev = symLink(v)
			}
			if c := tokenClass(t.Type); c != "" {
				ev = `<span class="` + c + `">` + ev + `</span>`
			}
			b.WriteString(ev)
		}
		out[i] = template.HTML(b.String())
	}
	return out
}

func (b *bctx) blob(w http.ResponseWriter, r *http.Request) {
	rc, size, bin, err := b.g.Blob(r.Context(), b.ref, b.path)
	if err != nil {
		b.fail(w, r, err)
		return
	}
	defer rc.Close()
	d := b.page(r, "code", map[string]any{"Size": size, "RawURL": b.url("raw", b.path), "BlameURL": b.url("blame", b.path),
		"HistoryURL": b.url("commits", "") + "?path=" + url.QueryEscape(b.path),
		"Crumbs":     b.crumbs("blob"), "RefSelect": b.refSelect("tree"), "RefKind": b.kind})
	_, isImg := imageTypes[strings.ToLower(path.Ext(b.path))]
	switch {
	case isImg:
		d["Image"] = true
	case bin || size > maxHighlight:
		d["NoView"] = true
	default:
		data, err := io.ReadAll(rc)
		if err != nil {
			b.s.Fail(w, r, err)
			return
		}
		if ext := strings.ToLower(path.Ext(b.path)); ext == ".md" || ext == ".markdown" {
			d["IsMarkdown"], d["PreviewURL"], d["SourceURL"] = true, b.url("blob", b.path), b.url("blob", b.path)+"?display=source"
			if r.URL.Query().Get("display") != "source" { // GitHub-style: rendered by default, ?display=source for the code
				d["Markdown"] = b.renderReadme(b.path, data)
			}
		}
		if d["Markdown"] == nil {
			text := strings.TrimSuffix(string(data), "\n")
			lines := strings.Split(text, "\n")
			if len(data) == 0 {
				lines = nil
			}
			type line struct {
				N    int
				HTML template.HTML
			}
			d["NavStatus"] = ""
			var symbols map[string]bool // names with a definition in this repo+commit; nil until indexed
			if codenav.Detect(b.path) != "" {
				if sha, err := b.g.ResolveRef(r.Context(), b.ref); err == nil {
					st, _ := b.s.Codenav.Ensure(r.Context(), b.rp.ID, sha)
					if d["NavStatus"] = st; st == "done" {
						symbols, _ = b.s.Codenav.KnownSymbols(r.Context(), b.rp.ID, sha, b.path)
					}
				}
			}
			d["NavURL"], d["NavPath"] = b.base+"/codenav", b.path
			d["Outline"] = outline(b.path, data)
			rendered := renderBlob(lines, lexerFor(b.path), symbols)
			ls := make([]line, len(lines))
			for i := range lines {
				ls[i] = line{i + 1, rendered[i]}
			}
			d["Lines"] = ls
		}
	}
	var open []string
	if dir := path.Dir(b.path); dir != "." {
		open = strings.Split(dir, "/")
	}
	if tree, err := b.treeList(r.Context(), "", open); err == nil {
		d["Tree"] = tree
	}
	b.s.Render(w, r, 200, "browse_blob", Page{Title: path.Base(b.path) + " · " + b.rp.Owner + "/" + b.rp.Name, Wide: true, Data: d})
}

func (b *bctx) raw(w http.ResponseWriter, r *http.Request) {
	rc, size, bin, err := b.g.Blob(r.Context(), b.ref, b.path)
	if err != nil {
		b.fail(w, r, err)
		return
	}
	defer rc.Close()
	ext := strings.ToLower(path.Ext(b.path))
	h := w.Header()
	ct := "text/plain; charset=utf-8"
	if t, ok := imageTypes[ext]; ok {
		ct = t
	} else if bin {
		ct = "application/octet-stream"
	}
	h.Set("Content-Type", ct)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	h.Set("Content-Length", strconv.FormatInt(size, 10))
	switch ext {
	case ".html", ".htm", ".xhtml", ".svg", ".xml":
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(b.path)}))
	}
	io.Copy(w, rc)
}

func (b *bctx) blame(w http.ResponseWriter, r *http.Request) {
	rc, size, bin, err := b.g.Blob(r.Context(), b.ref, b.path)
	if err != nil {
		b.fail(w, r, err)
		return
	}
	rc.Close()
	if bin || size > maxHighlight {
		http.Redirect(w, r, b.url("blob", b.path), http.StatusSeeOther)
		return
	}
	bl, err := b.g.Blame(r.Context(), b.ref, b.path)
	if err != nil {
		b.fail(w, r, err)
		return
	}
	// group consecutive lines of one commit so the commit column is shown once
	type grp struct {
		First  bool
		Line   int
		SHA    string
		Author string
		Sum    string
		Time   string
		Text   string
	}
	rows := make([]grp, len(bl))
	for i, l := range bl {
		rows[i] = grp{!(i > 0 && bl[i-1].SHA == l.SHA), l.Line, l.SHA, l.Author, l.Summary, l.Time.Format("2006-01-02"), l.Text}
	}
	d := b.page(r, "code", map[string]any{"Rows": rows, "Crumbs": b.crumbs("blame"), "BlobURL": b.url("blob", b.path), "RawURL": b.url("raw", b.path)})
	b.s.Render(w, r, 200, "browse_blame", Page{Title: "Blame " + path.Base(b.path) + " · " + b.rp.Owner + "/" + b.rp.Name, Data: d})
}

var chromaCSS = sync.OnceValue(func() []byte {
	f := chromahtml.New(chromahtml.WithClasses(true))
	var buf bytes.Buffer
	// light rules must not leak into dark mode (github-dark omits some classes, e.g. punctuation)
	buf.WriteString("@media not (prefers-color-scheme:dark){")
	f.WriteCSS(&buf, styles.Get("github"))
	buf.WriteString("}@media (prefers-color-scheme:dark){")
	f.WriteCSS(&buf, styles.Get("github-dark"))
	buf.WriteString("}")
	return buf.Bytes()
})

func serveChromaCSS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Write(chromaCSS())
}
