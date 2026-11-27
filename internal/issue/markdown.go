package issue

import (
	"bytes"
	"html/template"
	"regexp"
	"strings"

	"github.com/microcosm-cc/bluemonday"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

var sanitizer = newPolicy()

// newPolicy is UGCPolicy plus GFM task-list checkboxes (read-only) and table alignment; still no style, scripts or handlers.
func newPolicy() *bluemonday.Policy {
	p := bluemonday.UGCPolicy()
	p.AllowAttrs("type").Matching(regexp.MustCompile(`^checkbox$`)).OnElements("input")
	p.AllowAttrs("checked", "disabled").Matching(regexp.MustCompile(`^(|checked|disabled)$`)).OnElements("input")
	p.AllowAttrs("align").Matching(regexp.MustCompile(`^(left|right|center)$`)).OnElements("th", "td")
	return p
}

// GFM is goldmark's GFM set with table alignment as the align attribute (no style attrs reach the sanitizer).
var GFM = goldmark.WithExtensions(extension.Linkify, extension.NewTable(extension.WithTableCellAlignMethod(extension.TableCellAlignAttribute)), extension.Strikethrough, extension.TaskList)

// Sanitize cleans rendered markdown HTML and wraps it in Primer's markdown-body.
func Sanitize(html []byte) template.HTML {
	return template.HTML(`<div class="markdown-body">` + string(sanitizer.SanitizeBytes(html)) + `</div>`)
}

// RenderMarkdown renders untrusted markdown (goldmark, raw HTML dropped) and sanitizes the result (bluemonday).
func RenderMarkdown(src string) template.HTML { return RenderMarkdownIn(src, "") }

// RenderMarkdownIn is RenderMarkdown plus linking of #123 to issuesURL+"/123" (e.g. "/alice/tool/issues").
// Empty issuesURL disables the linking.
func RenderMarkdownIn(src, issuesURL string) template.HTML {
	opts := []goldmark.Option{GFM}
	if issuesURL != "" {
		opts = append(opts, goldmark.WithParserOptions(parser.WithInlineParsers(util.Prioritized(refParser{strings.TrimRight(issuesURL, "/")}, 999))))
	}
	var buf bytes.Buffer
	if err := goldmark.New(opts...).Convert([]byte(src), &buf); err != nil {
		return template.HTML(template.HTMLEscapeString(src))
	}
	return Sanitize(buf.Bytes())
}

// refParser turns "#123" (not glued to a word, not in code) into a link node.
type refParser struct{ base string }

func (refParser) Trigger() []byte { return []byte{'#'} }

func (p refParser) Parse(_ ast.Node, block text.Reader, _ parser.Context) ast.Node {
	line, seg := block.PeekLine()
	n := 1
	for n < len(line) && line[n] >= '0' && line[n] <= '9' {
		n++
	}
	word := func(c byte) bool {
		return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
	}
	if n == 1 || n > 9 || n < len(line) && word(line[n]) || seg.Start > 0 && word(block.Source()[seg.Start-1]) {
		return nil
	}
	block.Advance(n)
	l := ast.NewLink()
	l.Destination = []byte(p.base + "/" + string(line[1:n]))
	l.AppendChild(l, ast.NewString(line[:n]))
	return l
}
