package codenav

import (
	"strings"
	"testing"
)

// Each fixture has definitions and globals plus locals that must not show up.
func TestOutline(t *testing.T) {
	cases := []struct{ file, src, want string }{
		{"a.go", "package a\n\nconst Max = 1\n\nvar (\n\tcount int\n\tother = 2\n)\n\nvar solo string\n\ntype T struct{}\n\nfunc (T) M() {}\n\nfunc F() {\n\tconst local = 1\n\tvar loc int\n\t_ = loc\n}\n",
			"Max:constant count:variable other:variable solo:variable T:type M:method F:function"},
		{"a.py", "LIMIT = 10\nname = 'x'\n\nclass C:\n    attr = 1\n    def m(self):\n        loc = 1\n        def inner(): pass\n\ndef f():\n    z = 1\n",
			"LIMIT:constant name:variable C:class m:function f:function"},
		{"a.js", "const A = 1;\nlet b = 2;\nvar c = 3;\nexport const D = 4;\nfunction f() { const loc = 1; function inner() {} }\nclass K { m() { let q = 1; } }\n",
			"A:constant b:variable c:variable D:constant f:function K:class m:method"},
		{"a.ts", "const A = 1;\nexport let b = 2;\ninterface I {}\ntype Alias = string;\nenum E { X }\nfunction f() { const loc = 1; }\n",
			"A:constant b:variable I:interface Alias:type E:type f:function"},
		{"a.rs", "const MAX: u32 = 1;\nstatic mut N: u32 = 0;\nstruct S;\nimpl S { const C: u32 = 1; fn m(&self) { let x = 1; } }\nfn f() { const L: u32 = 1; fn inner() {} }\nmod md {}\n",
			"MAX:constant N:variable S:class m:function f:function md:module"},
		{"a.c", "#define MAXN 10\n#define SQ(x) ((x)*(x))\nint counter = 0;\nstatic const int LIM = 5;\nint plain;\nstruct P { int x; };\nint f(void) { int loc = 1; return loc; }\n",
			"MAXN:constant SQ:function counter:variable LIM:constant plain:variable P:class f:function"},
		{"a.cpp", "#define MAXN 10\nint counter = 0;\nclass K {};\nint f() { int loc = 1; return loc; }\n",
			"MAXN:constant counter:variable K:class f:function"},
		{"A.java", "class A {\n  static final int MAX = 1;\n  static int count;\n  int inst;\n  void m() { int loc = 1; }\n}\ninterface I {}\n",
			"A:class MAX:constant count:variable m:method I:interface"},
		{"A.cs", "class A {\n  const int Max = 1;\n  static int count;\n  int inst;\n  void M() { int loc = 1; }\n}\n",
			"A:class Max:constant count:variable M:method"},
		{"a.rb", "MAX = 1\nclass C\n  def m\n    loc = 1\n  end\nend\nmodule M; end\n",
			"MAX:constant C:class m:method M:module"},
		{"a.php", "<?php\nconst MAX = 1;\ndefine('LIM', 2);\n$g = 3;\nfunction f() { $loc = 1; }\nclass C { function m() {} }\n",
			"MAX:constant LIM:constant $g:variable f:function C:class m:method"},
		{"a.sh", "LIMIT=1\nname=x\nf() {\n  loc=1\n}\n",
			"LIMIT:constant name:variable f:function"},
	}
	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) {
			got, err := Outline(Detect(c.file), []byte(c.src))
			if err != nil {
				t.Fatal(err)
			}
			var s []string
			last := 0
			for _, o := range got {
				s = append(s, o.Name+":"+o.Kind)
				if o.Line < last {
					t.Errorf("not in line order: %+v", got)
				}
				last = o.Line
			}
			if g := strings.Join(s, " "); g != c.want {
				t.Fatalf("got  %s\nwant %s", g, c.want)
			}
		})
	}
	if got, _ := Outline("go", make([]byte, MaxFileSize+1)); got != nil {
		t.Fatal("oversized file must yield no outline")
	}
}
