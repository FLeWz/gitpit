package web

import (
	"html"
	"regexp"
	"strings"
)

// Log rendering: ANSI SGR colours become <span class="aNN"> and GitLab section markers become
// marker divs that static/ci.js nests into <details>. Everything else (including every other
// escape sequence) is dropped or HTML-escaped, so log content can never inject markup.

// ansiState is the colour that is still active at the end of the previous line.
type ansiState struct {
	fg   string // SGR colour code "30".."37","90".."97" or ""
	bold bool
}

var sectionRe = regexp.MustCompile(`^(?:\x1b\[0K)?section_(start|end):\d+:([A-Za-z0-9_.-]+)(?:\[([^\]]*)\])?\r(?:\x1b\[0K)?(.*)$`)

// ansiHTML renders a whole log text with fresh state.
func ansiHTML(s string) string { return (&ansiState{}).render(s) }

// render converts complete lines to <div class="l"> elements (no newlines in the output).
func (a *ansiState) render(chunk string) string {
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimSuffix(chunk, "\n"), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if m := sectionRe.FindStringSubmatch(line); m != nil {
			switch {
			case m[1] == "end":
				b.WriteString(`<div class="l secend"></div>`)
			default:
				cls := "l sec"
				if strings.Contains(m[3], "collapsed=true") {
					cls += " col"
				}
				head := strings.TrimSpace(a.text(m[4]))
				if head == "" {
					head = html.EscapeString(m[2])
				}
				b.WriteString(`<div class="` + cls + `">` + head + `</div>`)
			}
			continue
		}
		if i := strings.LastIndexByte(line, '\r'); i >= 0 && i < len(line)-1 {
			line = line[i+1:] // progress bars redraw with \r: keep the final state
		}
		b.WriteString(`<div class="l">` + a.text(line) + `</div>`)
	}
	return b.String()
}

// text converts one line's escapes; the colour state carries over to the next call.
func (a *ansiState) text(s string) string {
	var b strings.Builder
	open := false
	set := func() {
		if open {
			b.WriteString("</span>")
			open = false
		}
		if a.fg != "" || a.bold {
			b.WriteString(`<span class="`)
			if a.fg != "" {
				b.WriteString("a" + a.fg)
			}
			if a.bold {
				b.WriteString(" ab")
			}
			b.WriteString(`">`)
			open = true
		}
	}
	set()
	start := 0
	flush := func(end int) { b.WriteString(html.EscapeString(strings.ReplaceAll(s[start:end], "\r", ""))) }
	for i := 0; i < len(s); {
		if s[i] != 0x1b {
			i++
			continue
		}
		flush(i)
		j := i + 1
		if j < len(s) && s[j] == '[' { // CSI: parameters then one final byte 0x40-0x7e
			k := j + 1
			for k < len(s) && (s[k] < 0x40 || s[k] > 0x7e) {
				k++
			}
			if k < len(s) {
				if s[k] == 'm' {
					a.sgr(s[j+1 : k])
					set()
				}
				k++
			}
			i, start = k, k
			continue
		}
		i, start = j, j // lone ESC (or unsupported sequence start): drop just the ESC byte
	}
	flush(len(s))
	if open {
		b.WriteString("</span>")
	}
	return b.String()
}

func (a *ansiState) sgr(params string) {
	if params == "" {
		params = "0"
	}
	ps := strings.Split(params, ";")
	for i := 0; i < len(ps); i++ {
		p := ps[i]
		switch {
		case p == "38" || p == "48": // 256/true colour: ignore, but skip its arguments
			if i+1 < len(ps) && ps[i+1] == "5" {
				i += 2
			} else if i+1 < len(ps) && ps[i+1] == "2" {
				i += 4
			}
		case p == "0" || p == "":
			*a = ansiState{}
		case p == "1":
			a.bold = true
		case p == "22":
			a.bold = false
		case p == "39":
			a.fg = ""
		case len(p) == 2 && p[0] == '3' && p[1] >= '0' && p[1] <= '7', len(p) == 2 && p[0] == '9' && p[1] >= '0' && p[1] <= '7':
			a.fg = p
		}
	}
}
