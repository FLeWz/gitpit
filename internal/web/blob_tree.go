package web

import (
	"context"
	"html/template"
	"net/http"
	"path"
	"strings"

	"gitpit/internal/codenav"
)

// treeMax caps one directory listing in the blob-page tree (one ls-tree per request, never recursive).
const treeMax = 1000

// treeList renders the entries of dir as a <ul>; directories named by open (path segments below dir)
// are expanded server-side, every other directory loads lazily from /tree-fragment on toggle.
func (b *bctx) treeList(ctx context.Context, dir string, open []string) (template.HTML, error) {
	es, err := b.g.ListTree(ctx, b.ref, dir)
	if err != nil {
		return "", err
	}
	h := template.HTMLEscapeString
	var sb strings.Builder
	sb.WriteString(`<ul class="ft-list">`)
	for i, e := range es {
		if i == treeMax {
			sb.WriteString(`<li class="color-fg-muted f6 px-2">… more entries not shown</li>`)
			break
		}
		p, n := path.Join(dir, e.Name), h(e.Name)
		switch e.Type {
		case "tree":
			sb.WriteString(`<li><details data-src="` + h(b.url("tree-fragment", p)) + `"`)
			var kids template.HTML
			if len(open) > 0 && open[0] == e.Name {
				if kids, err = b.treeList(ctx, p, open[1:]); err != nil {
					return "", err
				}
				sb.WriteString(" open")
			}
			sb.WriteString(`><summary data-name="` + n + `">` + string(icon("chevron-right", 12)) + string(icon("file-directory")) + `<span>` + n + `</span></summary>` + string(kids) + `</details></li>`)
		case "blob":
			cur := ""
			if p == b.path {
				cur = ` ft-cur" aria-current="page`
			}
			sb.WriteString(`<li><a class="ft-file` + cur + `" data-name="` + n + `" href="` + h(b.url("blob", p)) + `" title="` + n + `">` + string(icon("file")) + `<span>` + n + `</span></a></li>`)
		default: // submodule
			sb.WriteString(`<li><span class="ft-file color-fg-muted" data-name="` + n + `">` + string(icon("file-directory")) + `<span>` + n + `</span></span></li>`)
		}
	}
	sb.WriteString(`</ul>`)
	return template.HTML(sb.String()), nil
}

// treeFragment: GET /tree-fragment/<ref>/<dir> returns the <ul> for one directory (lazy tree).
func (b *bctx) treeFragment(w http.ResponseWriter, r *http.Request) {
	ul, err := b.treeList(r.Context(), b.path, nil)
	if err != nil {
		b.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(ul))
}

type outlineItem struct {
	Name, Kind string
	Line       int
}

// outline lists the definitions of a file in source order ("Symbols in this file"); nil for unsupported languages.
func outline(file string, src []byte) []outlineItem {
	lang := codenav.Detect(file)
	if lang == "" {
		return nil
	}
	tags, err := codenav.Extract(lang, src)
	if err != nil {
		return nil
	}
	var out []outlineItem
	for _, t := range tags {
		if t.IsDef {
			out = append(out, outlineItem{t.Name, t.Kind, t.Line})
		}
	}
	return out
}
