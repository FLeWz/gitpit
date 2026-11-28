package codenav

import "testing"

func TestLangOf(t *testing.T) {
	for p, want := range map[string]string{
		"main.go": "Go", "a/b/app.PY": "Python", "x.tsx": "TSX", "x.jsx": "JSX", "x.ts": "TypeScript", "Makefile": "Makefile", "sub/GNUmakefile": "Makefile",
		"Dockerfile": "Dockerfile", "docker/Dockerfile.dev": "Dockerfile", "x.dockerfile": "Dockerfile", "run.sh": "Shell", "x.bash": "Bash", "lib.h": "C",
		"a.cpp": "C++", "a.cs": "C#", "q.sql": "SQL", "f.pgsql": "PLpgSQL", "m.tf": "HCL", "a.proto": "Protocol Buffer", "n.ipynb": "Jupyter Notebook",
		"b.bat": "Batchfile", "p.ps1": "PowerShell", "x.s": "Assembly", "v.vim": "Vim Script", "x.vue": "Vue", "x.svelte": "Svelte", "x.nix": "Nix",
		"Gemfile": "Ruby", "a.scss": "SCSS", "x.hs": "Haskell", "x.ex": "Elixir", "x.dart": "Dart", "x.pl": "Perl", "x.R": "R", "x.lua": "Lua",
		// data, prose, images, binaries, unknown: never counted
		"a.json": "", "a.yaml": "", "a.yml": "", "a.toml": "", "README.md": "", "a.xml": "", "a.txt": "", "a.csv": "", "logo.svg": "", "a.png": "", "go.sum": "", "yarn.lock": "", "package-lock.json": "",
		// vendored / minified / generated
		"vendor/x/y.go": "", "web/node_modules/a/b.js": "", "third_party/z.c": "", "app.min.js": "", "a.min.css": "", "api/x.pb.go": "", "x_pb2.py": "",
	} {
		if got, color, ok := LangOf(p); got != want || ok != (want != "") || (ok && color[0] != '#') {
			t.Errorf("%s: %q %q %v, want %q", p, got, color, ok, want)
		}
	}
}

func TestLangShares(t *testing.T) {
	sum := func(s []LangShare) (n int) {
		for _, l := range s {
			n += l.Tenths
		}
		return
	}
	if LangShares(nil, 6) != nil || LangShares(map[string]int64{"Go": 0}, 6) != nil {
		t.Fatal("no bytes must give no shares")
	}
	// 1/3 each: largest remainder makes them add up to exactly 100.0
	s := LangShares(map[string]int64{"Go": 1, "Python": 1, "Rust": 1}, 6)
	if sum(s) != 1000 || len(s) != 3 || s[0].Name != "Go" || s[0].Tenths != 334 || s[1].Tenths != 333 {
		t.Fatalf("%+v", s)
	}
	// 8 languages: top 6, the rest as Other; tiny (<0.1%) ones fold into Other too
	b := map[string]int64{"Go": 5000, "Python": 4000, "Rust": 3000, "C": 2000, "Lua": 1000, "Dart": 900, "Perl": 800, "R": 700, "Nix": 1}
	s = LangShares(b, 6)
	if len(s) != 7 || s[6].Name != "Other" || s[6].Color != OtherColor || s[6].Bytes != 800+700+1 || sum(s) != 1000 {
		t.Fatalf("%+v", s)
	}
	for _, l := range s[:6] {
		if l.Color != LangColor(l.Name) || l.Color == OtherColor {
			t.Errorf("colour of %s: %s", l.Name, l.Color)
		}
	}
	// only a tiny language next to a huge one: Other, not a 0.0% row
	s = LangShares(map[string]int64{"Go": 1_000_000, "Lua": 100}, 6)
	if len(s) != 1 && !(len(s) == 2 && s[1].Name == "Other" && s[1].Tenths > 0) || sum(s) != 1000 {
		t.Fatalf("%+v", s)
	}
}
