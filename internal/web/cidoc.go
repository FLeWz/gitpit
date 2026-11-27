package web

import (
	_ "embed"
	"html/template"
	"sync"

	"gitpit/internal/issue"
)

//go:embed doc.md
var ciDocMD string

var ciDocOnce = sync.OnceValue(func() template.HTML { return issue.RenderMarkdown(ciDocMD) })

// ciDocHTML is the CI reference (doc.md) shown at the bottom of the pipelines page.
func ciDocHTML() template.HTML { return ciDocOnce() }
