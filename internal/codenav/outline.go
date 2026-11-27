package codenav

import (
	"context"
	"embed"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"

	sitter "github.com/smacker/go-tree-sitter"
)

//go:embed queries/outline/*.scm
var outlineFS embed.FS

// OutlineItem is one entry of a file's symbol outline. Kind: function, method, class, type,
// interface, module, constant or variable (variables/constants are file-level only).
type OutlineItem struct {
	Name string
	Kind string
	Line int // 1-based
	Col  int // 0-based, bytes
}

var (
	omu    sync.Mutex
	ocache = map[Language]*sitter.Query{}
)

// Separate from the tags queries on purpose: the index and search must not see globals.
func outlineQuery(l Language, d langDef) (*sitter.Query, error) {
	omu.Lock()
	defer omu.Unlock()
	if q, ok := ocache[l]; ok {
		return q, nil
	}
	src, err := outlineFS.ReadFile("queries/outline/" + string(l) + ".scm")
	if err != nil {
		return nil, err
	}
	q, err := sitter.NewQuery(src, d.grammar())
	if err != nil {
		return nil, fmt.Errorf("compile %s outline query: %w", l, err)
	}
	ocache[l] = q
	return q, nil
}

// Enclosing nodes in which nothing counts as a global or a definition.
var localScopes = map[string]bool{
	"function_declaration": true, "method_declaration": true, "function_definition": true, "function_item": true,
	"method_definition": true, "arrow_function": true, "function_expression": true, "function": true, "lambda": true,
	"lambda_expression": true, "method": true, "singleton_method": true, "constructor_declaration": true,
	"anonymous_function_creation_expression": true, "generator_function_declaration": true, "func_literal": true,
}

// Scopes that make a constant/variable a member rather than a global.
var memberScopes = map[string]bool{"impl_item": true, "trait_item": true}

var upperName = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// Outline lists definitions and file-level constants/variables of src in source order.
// Files over MaxFileSize yield nothing. shortcut: no cache, a parse of <=512KB is a few ms; add an LRU by blob sha if it shows up in profiles.
func Outline(lang Language, src []byte) ([]OutlineItem, error) {
	d, ok := registry[lang]
	if !ok {
		return nil, fmt.Errorf("unsupported language %q", lang)
	}
	if len(src) > MaxFileSize {
		return nil, nil
	}
	q, err := outlineQuery(lang, d)
	if err != nil {
		return nil, err
	}
	p := sitter.NewParser()
	defer p.Close()
	p.SetLanguage(d.grammar())
	tree, err := p.ParseCtx(context.Background(), nil, src)
	if err != nil {
		return nil, err
	}
	defer tree.Close()
	qc := sitter.NewQueryCursor()
	defer qc.Close()
	qc.Exec(q, tree.RootNode())

	seen := map[[2]int]bool{}
	var out []OutlineItem
next:
	for {
		m, ok := qc.NextMatch()
		if !ok {
			break
		}
		var name, def, fn *sitter.Node
		kind := ""
		for _, c := range m.Captures {
			switch cn := q.CaptureNameForId(c.Index); {
			case cn == "name":
				name = c.Node
			case cn == "fn":
				fn = c.Node
			case strings.HasPrefix(cn, "definition."):
				kind, def = strings.TrimPrefix(cn, "definition."), c.Node
			}
		}
		if name == nil || def == nil {
			continue
		}
		if fn != nil && fn.Content(src) != "define" { // PHP define('X', ...)
			continue
		}
		global := kind == "constant" || kind == "variable"
		for a := def.Parent(); a != nil; a = a.Parent() {
			if localScopes[a.Type()] || (global && memberScopes[a.Type()]) {
				continue next
			}
		}
		nm := strings.Trim(name.Content(src), `'"`)
		if global {
			// words before the name: static/const/final/readonly decide what a declaration is
			words := strings.Fields(string(src[def.StartByte():name.StartByte()]))
			has := func(w string) bool {
				for _, x := range words {
					if x == w {
						return true
					}
				}
				return false
			}
			switch lang {
			case "java", "csharp":
				if !has("static") && !has("const") {
					continue
				}
				fallthrough
			case "c", "cpp":
				if has("const") || has("final") || has("readonly") {
					kind = "constant"
				}
			case "python", "bash":
				if upperName.MatchString(nm) {
					kind = "constant"
				}
			}
		}
		k := [2]int{int(name.StartPoint().Row), int(name.StartPoint().Column)}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, OutlineItem{nm, kind, k[0] + 1, k[1]})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].Col < out[j].Col
	})
	return out, nil
}
