package web

import (
	"bytes"
	"gitpit/internal/issue"
	"html/template"
	"net/url"
	"path"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

// renderReadme renders markdown through goldmark (no raw HTML) then sanitizes; other files are escaped <pre>.
// Relative links/images are rewritten to blob/raw URLs of the current ref.
func (b *bctx) renderReadme(name string, data []byte) template.HTML {
	if ext := strings.ToLower(path.Ext(name)); ext == ".md" || ext == ".markdown" {
		md := goldmark.New(issue.GFM)
		doc := md.Parser().Parse(text.NewReader(data), parser.WithContext(parser.NewContext()))
		dir := path.Dir(name) // name is the full repo path from ReadmeFinder
		_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
			if !entering {
				return ast.WalkContinue, nil
			}
			switch v := n.(type) {
			case *ast.Link:
				v.Destination = b.rewriteLink(dir, v.Destination, "blob")
			case *ast.Image:
				v.Destination = b.rewriteLink(dir, v.Destination, "raw")
			}
			return ast.WalkContinue, nil
		})
		var buf bytes.Buffer
		if md.Renderer().Render(&buf, data, doc) == nil {
			return issue.Sanitize(buf.Bytes())
		}
	}
	return template.HTML("<pre>" + template.HTMLEscapeString(string(data)) + "</pre>")
}

// rewriteLink maps a repo-relative destination to /<o>/<r>/<kind>/<ref>/<path>. Absolute URLs, schemes
// (javascript: included, the sanitizer drops it) and #anchors are left alone; paths that climb out of the repo become "#".
func (b *bctx) rewriteLink(dir string, dest []byte, kind string) []byte {
	u, err := url.Parse(string(dest))
	if err != nil || u.Scheme != "" || u.Host != "" || strings.HasPrefix(string(dest), "//") || u.Path == "" {
		return dest
	}
	p := u.Path
	if strings.HasPrefix(p, "/") {
		p = strings.TrimPrefix(p, "/")
	} else {
		p = path.Join(dir, p)
	}
	if p = path.Clean(p); p == ".." || strings.HasPrefix(p, "../") {
		return []byte("#")
	}
	if p == "." {
		p = ""
	}
	out := b.url(kind, p)
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	if u.Fragment != "" {
		out += "#" + url.PathEscape(u.Fragment)
	}
	return []byte(out)
}
