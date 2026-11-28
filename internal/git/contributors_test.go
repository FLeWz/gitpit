package git

import "testing"

func TestAggregateContributors(t *testing.T) {
	agg := map[string]*Contributor{}
	// newest first, as `git log` prints: the newest name of an email wins; emails differ by case only
	for _, a := range [][2]string{{"Ada L", "ADA@x.org"}, {"Bob", "bob@x.org"}, {"Ada Lovelace", "ada@x.org"}, {"Bob", "bob@x.org"}, {"Bob", "bob@x.org"}, {"Cy", "cy@x.org"}, {"Cy", "cy@x.org"}, {"NoMail", ""}} {
		addAuthor(agg, a[0], a[1])
	}
	got := sortContributors(agg)
	want := []struct {
		name string
		n    int
	}{{"Bob", 3}, {"Ada L", 2}, {"Cy", 2}, {"NoMail", 1}}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i, w := range want {
		if got[i].Name != w.name || got[i].Commits != w.n {
			t.Errorf("%d: %+v want %v", i, got[i], w)
		}
	}
}
