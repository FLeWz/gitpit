package repo

import "testing"

func TestGlobMatch(t *testing.T) {
	for _, c := range []struct {
		pat, s string
		want   bool
	}{
		{"main", "main", true}, {"main", "main2", false}, {"main", "xmain", false},
		{"*", "anything/at/all", true}, {"release/*", "release/1.0", true}, {"release/*", "release/", true},
		{"release/*", "release", false}, {"*-hotfix", "a-hotfix", true}, {"*-hotfix", "a-hotfix2", false},
		{"a*b*c", "aXbYc", true}, {"a*b*c", "abc", true}, {"a*b*c", "acb", false},
		{"ab*ba", "aba", false}, {"ab*ba", "abba", true},
	} {
		if got := globMatch(c.pat, c.s); got != c.want {
			t.Errorf("globMatch(%q,%q)=%v want %v", c.pat, c.s, got, c.want)
		}
	}
}
