package web

import (
	"strings"
	"testing"
)

func TestReadmeLinks(t *testing.T) {
	b := &bctx{base: "/o/r", ref: "main"}
	md := "[a](docs/x.md) ![i](img/a%20b.png) [up](../../etc) [abs](/LICENSE) [w](https://e.com/x) [j](javascript:alert(1)) [h](#top) [q](x.md?a=1#f)"
	out := string(b.renderReadme("sub/README.md", []byte(md)))
	for _, want := range []string{`href="/o/r/blob/main/sub/docs/x.md"`, `src="/o/r/raw/main/sub/img/a%20b.png"`,
		`href="/o/r/blob/main/LICENSE"`, `href="https://e.com/x"`, `href="#top"`, `href="/o/r/blob/main/sub/x.md?a=1#f"`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s in %s", want, out)
		}
	}
	if strings.Contains(out, "javascript") || strings.Contains(out, "etc") {
		t.Errorf("javascript url kept: %s", out)
	}
}

func TestReadmeGFM(t *testing.T) {
	b := &bctx{base: "/o/r", ref: "main"}
	out := string(b.renderReadme("README.md", []byte("| a |\n|---|\n| [x](y.md) |\n\n- [x] t\n\n~~s~~")))
	for _, want := range []string{"<table>", `type="checkbox"`, "<del>s</del>", `href="/o/r/blob/main/y.md"`, "markdown-body"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s in %s", want, out)
		}
	}
}
