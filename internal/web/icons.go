package web

import (
	"embed"
	"fmt"
	"html/template"
	"log/slog"
	"strings"
	"sync"
)

// icons/*.svg is a subset of Octicons (MIT, 16px set). Add an icon: copy
// node_modules/@primer/octicons/build/svg/<name>-16.svg to icons/<name>.svg.
//
//go:embed icons/*.svg
var iconFS embed.FS

var warned sync.Map

// icon renders an inline Octicon: {{icon "repo"}} or {{icon "repo" 20}}. Unknown names render nothing (logged once).
func icon(name string, size ...int) template.HTML {
	b, err := iconFS.ReadFile("icons/" + name + ".svg")
	if err != nil {
		if _, seen := warned.LoadOrStore(name, true); !seen {
			slog.Warn("unknown icon", "name", name)
		}
		return ""
	}
	sz := 16
	if len(size) > 0 && size[0] > 0 {
		sz = size[0]
	}
	// strip the source <svg ...> wrapper, keep the paths
	s := string(b)
	inner := s[strings.Index(s, ">")+1 : strings.LastIndex(s, "</svg>")]
	return template.HTML(fmt.Sprintf(`<svg class="octicon octicon-%s" viewBox="0 0 16 16" width="%d" height="%d" fill="currentColor" aria-hidden="true">%s</svg>`, name, sz, sz, inner))
}
