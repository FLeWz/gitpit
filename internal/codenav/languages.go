package codenav

import (
	"path"
	"sort"
	"strings"
)

// Language statistics for the repo sidebar: files are classified by extension/file name only (no content).
// Prose and data formats (JSON, YAML, TOML, Markdown, XML, text, CSV), images and binaries are not in the table,
// so they never count, like GitHub's bar.

type LangInfo struct {
	Name, Color string
	exts        []string // lowercase, with dot
	files       []string // exact file names, lowercase
}

var langTable = []LangInfo{
	{"Go", "#00ADD8", []string{".go"}, nil},
	{"Python", "#3572A5", []string{".py", ".pyw", ".pyi"}, nil},
	{"JavaScript", "#f1e05a", []string{".js", ".mjs", ".cjs"}, nil},
	{"JSX", "#f1e05a", []string{".jsx"}, nil},
	{"TypeScript", "#3178c6", []string{".ts", ".mts", ".cts"}, nil},
	{"TSX", "#3178c6", []string{".tsx"}, nil},
	{"HTML", "#e34c26", []string{".html", ".htm", ".gohtml", ".tmpl"}, nil},
	{"CSS", "#663399", []string{".css"}, nil},
	{"SCSS", "#c6538c", []string{".scss", ".sass"}, nil},
	{"Shell", "#89e051", []string{".sh", ".zsh", ".ksh"}, nil},
	{"Bash", "#89e051", []string{".bash"}, []string{".bashrc"}},
	{"Makefile", "#427819", []string{".mk"}, []string{"makefile", "gnumakefile"}},
	{"Dockerfile", "#384d54", []string{".dockerfile"}, []string{"dockerfile", "containerfile"}},
	{"Rust", "#dea584", []string{".rs"}, nil},
	{"C", "#555555", []string{".c", ".h"}, nil},
	{"C++", "#f34b7d", []string{".cc", ".cpp", ".cxx", ".hpp", ".hh", ".hxx"}, nil},
	{"C#", "#178600", []string{".cs"}, nil},
	{"Java", "#b07219", []string{".java"}, nil},
	{"Kotlin", "#A97BFF", []string{".kt", ".kts"}, nil},
	{"Swift", "#F05138", []string{".swift"}, nil},
	{"Ruby", "#701516", []string{".rb", ".rake", ".gemspec"}, []string{"gemfile", "rakefile"}},
	{"PHP", "#4F5D95", []string{".php"}, nil},
	{"Lua", "#000080", []string{".lua"}, nil},
	{"SQL", "#e38c00", []string{".sql"}, nil},
	{"PLpgSQL", "#336790", []string{".pgsql", ".plpgsql"}, nil},
	{"Vue", "#41b883", []string{".vue"}, nil},
	{"Svelte", "#ff3e00", []string{".svelte"}, nil},
	{"Dart", "#00B4AB", []string{".dart"}, nil},
	{"Elixir", "#6e4a7e", []string{".ex", ".exs"}, nil},
	{"Haskell", "#5e5086", []string{".hs"}, nil},
	{"Perl", "#0298c3", []string{".pl", ".pm"}, nil},
	{"R", "#198CE7", []string{".r"}, nil},
	{"Nix", "#7e7eff", []string{".nix"}, nil},
	{"HCL", "#844FBA", []string{".tf", ".hcl", ".tfvars"}, nil},
	{"Protocol Buffer", "#a0a0a0", []string{".proto"}, nil},
	{"Jupyter Notebook", "#DA5B0B", []string{".ipynb"}, nil},
	{"Batchfile", "#C1F12E", []string{".bat", ".cmd"}, nil},
	{"PowerShell", "#012456", []string{".ps1", ".psm1"}, nil},
	{"Assembly", "#6E4C13", []string{".asm", ".s"}, nil},
	{"Vim Script", "#199f4b", []string{".vim"}, []string{".vimrc"}},
}

// OtherColor is the legend colour of the grouped "Other" entry.
const OtherColor = "#ededed"

var (
	langByExt  = map[string]*LangInfo{}
	langByFile = map[string]*LangInfo{}
)

func init() {
	for i := range langTable {
		l := &langTable[i]
		for _, e := range l.exts {
			langByExt[e] = l
		}
		for _, f := range l.files {
			langByFile[f] = l
		}
	}
}

var skipSuffixes = []string{".min.js", ".min.css", ".pb.go", ".pb.gw.go", "_pb2.py", "_pb2_grpc.py", ".generated.go", ".designer.cs", ".bundle.js"}

// LangOf classifies a repo path; ok=false for unknown, data, vendored, minified or generated files.
func LangOf(p string) (name, color string, ok bool) {
	if ShouldSkip(p, 0, "") {
		return "", "", false
	}
	base := strings.ToLower(path.Base(p))
	for _, s := range skipSuffixes {
		if strings.HasSuffix(base, s) {
			return "", "", false
		}
	}
	l := langByFile[base]
	if l == nil && strings.HasPrefix(base, "dockerfile.") {
		l = langByFile["dockerfile"]
	}
	if l == nil {
		l = langByExt[path.Ext(base)]
	}
	if l == nil {
		return "", "", false
	}
	return l.Name, l.Color, true
}

// LangColor returns the built-in colour of a language name (so templates never take a colour from data).
func LangColor(name string) string {
	for i := range langTable {
		if langTable[i].Name == name {
			return langTable[i].Color
		}
	}
	return OtherColor
}

// LangShare is one legend/bar entry; Tenths is the share in 0.1% units (the shares of a result sum to exactly 1000).
type LangShare struct {
	Name, Color string
	Bytes       int64
	Tenths      int
}

// LangShares turns bytes per language into at most `top` entries plus "Other" (the rest and everything under 0.1%).
// Percentages are rounded to 0.1 with the largest-remainder method, so they add up to 100.0.
func LangShares(bytes map[string]int64, top int) []LangShare {
	var total int64
	var all []LangShare
	for n, b := range bytes {
		if b > 0 {
			total += b
			all = append(all, LangShare{Name: n, Bytes: b})
		}
	}
	if total == 0 {
		return nil
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Bytes != all[j].Bytes {
			return all[i].Bytes > all[j].Bytes
		}
		return all[i].Name < all[j].Name
	})
	var out []LangShare
	var other int64
	for i, l := range all {
		if i < top && l.Bytes*1000 >= total { // >= 0.1%
			l.Color = LangColor(l.Name)
			out = append(out, l)
		} else {
			other += l.Bytes
		}
	}
	if other > 0 {
		out = append(out, LangShare{Name: "Other", Color: OtherColor, Bytes: other})
	}
	type rem struct {
		i int
		r int64
	}
	var rems []rem
	left := 1000
	for i := range out {
		out[i].Tenths = int(out[i].Bytes * 1000 / total)
		left -= out[i].Tenths
		rems = append(rems, rem{i, out[i].Bytes * 1000 % total})
	}
	sort.SliceStable(rems, func(a, b int) bool { return rems[a].r > rems[b].r })
	for k := 0; left > 0 && len(rems) > 0; k, left = (k+1)%len(rems), left-1 {
		out[rems[k].i].Tenths++
	}
	kept := out[:0]
	for _, l := range out {
		if l.Tenths > 0 {
			kept = append(kept, l)
		}
	}
	return kept
}
