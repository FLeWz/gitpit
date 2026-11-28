package repo

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"gitpit/internal/db"
)

func TestValidWebsite(t *testing.T) {
	for in, ok := range map[string]bool{
		"": true, "https://example.com": true, "http://example.com/a?b=c#d": true, "https://a.b:8080/x": true, "HTTPS://EXAMPLE.COM": true,
		"javascript:alert(1)": false, "data:text/html,x": false, "ftp://example.com": false, "//example.com": false, "example.com": false,
		"https://": false, "https:///path": false, "https://exa mple.com": false, "https://a.com/\n": false, "https://" + strings.Repeat("a", 250) + ".com": false,
		"https://" + strings.Repeat("a", 240): true,
	} {
		if err := ValidWebsite(in); (err == nil) != ok {
			t.Errorf("ValidWebsite(%q) = %v, want ok=%v", in, err, ok)
		}
	}
}

func TestParseTopics(t *testing.T) {
	got, err := ParseTopics(" Go, web-app  go\nCLI ")
	if err != nil || !reflect.DeepEqual(got, []string{"go", "web-app", "cli"}) {
		t.Fatalf("%v %v", got, err)
	}
	if got, err := ParseTopics(""); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty: %#v %v", got, err)
	}
	var many []string
	for i := range 21 {
		many = append(many, "t"+strings.Repeat("x", i))
	}
	for name, in := range map[string]string{"too many": strings.Join(many, " "), "leading dash": "-a", "underscore": "a_b", "slash": "a/b", "dot": "a.b", "quote": `a"b`, "unicode": "é",
		"too long": strings.Repeat("a", 36), "colon": "topic:x"} {
		if _, err := ParseTopics(in); err == nil {
			t.Errorf("%s: %q accepted", name, in)
		}
	}
	if _, err := ParseTopics(strings.Repeat("a", 35)); err != nil {
		t.Error("35 chars is allowed")
	}
}

func TestSettingsWebsiteTopicsRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := &Store{DB: db.TestPool(t), Root: t.TempDir()}
	r, err := s.Create(ctx, mkUser(t, s, "alice"), "proj", CreateOpts{Visibility: "public", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Website != "" || len(r.Topics) != 0 {
		t.Fatalf("defaults: %+v", r)
	}
	st := Settings{Description: "d", Visibility: "public", DefaultBranch: "main", MergeRequestsEnabled: true, IssuesEnabled: true, MRMergeStrategy: "merge",
		Website: "https://example.com/x", Topics: []string{"go", "web"}}
	if err := s.UpdateSettings(ctx, r, st); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, nil, "alice", "proj")
	if err != nil || got.Website != st.Website || !reflect.DeepEqual(got.Topics, st.Topics) {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	for _, bad := range []Settings{{Website: "javascript:alert(1)"}, {Topics: []string{"Bad Topic"}}, {Topics: make([]string, 21)}} {
		b := st
		b.Website, b.Topics = bad.Website, bad.Topics
		if err := s.UpdateSettings(ctx, r, b); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	st.Website, st.Topics = "", nil // clearing works and stores {} not NULL
	if err := s.UpdateSettings(ctx, r, st); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(ctx, nil, "alice", "proj"); got.Website != "" || len(got.Topics) != 0 {
		t.Fatalf("cleared: %+v", got)
	}
}
