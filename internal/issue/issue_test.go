package issue

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"gitpit/internal/db"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

type env struct {
	s                      *Store
	rs                     *repo.Store
	owner, bob, carol, dan *user.User // bob: write collaborator, carol: plain reader, dan: not allowed (private repo)
	rp                     *repo.Repo
	view                   func(u *user.User) *repo.Repo
}

func setup(t *testing.T, visibility string) *env {
	ctx := context.Background()
	pool := db.TestPool(t)
	mk := func(n string) *user.User {
		u, err := user.Create(ctx, pool, n, n+"@x.org", "user", "x")
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	e := &env{s: &Store{DB: pool}, rs: &repo.Store{DB: pool, Root: t.TempDir()}, owner: mk("owner"), bob: mk("bob"), carol: mk("carol"), dan: mk("dan")}
	if _, err := e.rs.Create(ctx, e.owner, "r", repo.CreateOpts{Visibility: visibility}); err != nil {
		t.Fatal(err)
	}
	e.view = func(u *user.User) *repo.Repo {
		rp, err := e.rs.Get(ctx, u, "owner", "r")
		if err != nil {
			t.Fatal(err)
		}
		return rp
	}
	e.rp = e.view(e.owner)
	if err := e.rs.SetCollaborator(ctx, e.rp, "bob", "write"); err != nil {
		t.Fatal(err)
	}
	if err := e.rs.SetCollaborator(ctx, e.rp, "carol", "read"); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestConcurrentCreateNumbers(t *testing.T) {
	e := setup(t, "public")
	ctx := context.Background()
	const n = 20
	var wg sync.WaitGroup
	nums := make(chan int64, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			i, err := e.s.Create(ctx, e.carol, e.view(e.carol), "t", "")
			if err != nil {
				t.Error(err)
				return
			}
			nums <- i.Number
		}()
	}
	wg.Wait()
	close(nums)
	seen := map[int64]bool{}
	for x := range nums {
		seen[x] = true
	}
	for i := int64(1); i <= n; i++ {
		if !seen[i] {
			t.Fatalf("numbers not 1..%d unique: %v", n, seen)
		}
	}
}

func TestFiltersSearchCounts(t *testing.T) {
	e := setup(t, "private")
	ctx := context.Background()
	rp := e.view(e.bob)
	a, _ := e.s.Create(ctx, e.carol, e.view(e.carol), "Crash on startup", "stack trace mentions widgets")
	b, _ := e.s.Create(ctx, e.bob, rp, "Add dark mode", "please")
	c, _ := e.s.Create(ctx, e.bob, rp, "Typo", "")
	if err := e.s.CreateLabel(ctx, e.bob, rp, "bug", "#d73a4a"); err != nil {
		t.Fatal(err)
	}
	labels, _ := e.s.Labels(ctx, rp.ID)
	e.s.Attach(ctx, e.bob, rp, a.Number, labels[0].ID)
	e.s.SetAssignee(ctx, e.bob, rp, b.Number, e.bob.ID)
	e.s.AddComment(ctx, e.carol, e.view(e.carol), a.Number, "me too")
	e.s.Close(ctx, e.bob, rp, c.Number)

	list := func(f Filter) *Result {
		r, err := e.s.List(ctx, rp.ID, f)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	names := func(r *Result) string {
		var s []string
		for _, i := range r.Issues {
			s = append(s, i.Title)
		}
		return strings.Join(s, "|")
	}
	if r := list(Filter{}); names(r) != "Add dark mode|Crash on startup" || r.Open != 2 || r.Closed != 1 {
		t.Fatalf("default: %s %d %d", names(r), r.Open, r.Closed)
	}
	if r := list(Filter{State: "closed"}); names(r) != "Typo" {
		t.Fatal(names(r))
	}
	if r := list(Filter{Label: "bug"}); names(r) != "Crash on startup" || r.Issues[0].Comments != 1 || len(r.Issues[0].Labels) != 1 || r.Issues[0].Author != "carol" {
		t.Fatalf("label: %+v", r.Issues)
	}
	if r := list(Filter{Assignee: "bob"}); names(r) != "Add dark mode" || r.Issues[0].Assignee != "bob" {
		t.Fatal(names(r))
	}
	if r := list(Filter{Author: "carol"}); names(r) != "Crash on startup" {
		t.Fatal(names(r))
	}
	if r := list(Filter{Query: "widget"}); names(r) != "Crash on startup" { // stemmed body match
		t.Fatal(names(r))
	}
	if r := list(Filter{Query: "widgets -crash"}); len(r.Issues) != 0 {
		t.Fatal(names(r))
	}
	if r := list(Filter{Query: "mode", State: "closed"}); len(r.Issues) != 0 || r.Open != 1 {
		t.Fatal("search counts")
	}
	// no N+1: list over many issues still costs 2 queries (structural: Labels/assignee/comments are inline), spot-check paging
	for i := 0; i < PerPage; i++ {
		e.s.Create(ctx, e.bob, rp, "bulk", "")
	}
	if r := list(Filter{}); len(r.Issues) != PerPage || !r.HasNext {
		t.Fatalf("paging %d %v", len(r.Issues), r.HasNext)
	}
	if r := list(Filter{Page: 2}); len(r.Issues) != 2 || r.HasNext {
		t.Fatalf("page 2: %d", len(r.Issues))
	}
}

func TestPermissions(t *testing.T) {
	e := setup(t, "private")
	ctx := context.Background()
	forbid := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s: %v", what, err)
		}
	}
	forbid("create by outsider", func() error { _, err := e.s.Create(ctx, e.dan, e.view(e.dan), "x", ""); return err }())
	forbid("create anonymous", func() error { _, err := e.s.Create(ctx, nil, e.view(nil), "x", ""); return err }())
	i, err := e.s.Create(ctx, e.carol, e.view(e.carol), "mine", "") // reader may open issues
	if err != nil {
		t.Fatal(err)
	}
	rc, rb := e.view(e.carol), e.view(e.bob)
	if err := e.s.Update(ctx, e.carol, rc, i.Number, "mine2", "b"); err != nil { // author
		t.Fatal(err)
	}
	if err := e.s.Close(ctx, e.bob, rb, i.Number); err != nil { // write access
		t.Fatal(err)
	}
	other, _ := e.s.Create(ctx, e.bob, rb, "bobs", "")
	forbid("reader closes other's issue", e.s.Close(ctx, e.carol, rc, other.Number))
	forbid("reader edits other's issue", e.s.Update(ctx, e.carol, rc, other.Number, "x", ""))
	forbid("author assigns without write", e.s.SetAssignee(ctx, e.carol, rc, i.Number, e.bob.ID))
	if err := e.s.SetAssignee(ctx, e.bob, rb, i.Number, e.carol.ID); err == nil { // reader isn't assignable
		t.Fatal("assigned a reader")
	}
	forbid("label as reader", e.s.CreateLabel(ctx, e.carol, rc, "x", "#000000"))
	if err := e.s.CreateLabel(ctx, e.bob, rb, "x", "red"); err == nil {
		t.Fatal("bad color accepted")
	}
	if err := e.s.CreateLabel(ctx, e.bob, rb, "x", "#000000"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.CreateLabel(ctx, e.bob, rb, "x", "#000000"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("dup label: %v", err)
	}

	// comments: author or repo admin only
	e.s.AddComment(ctx, e.carol, rc, i.Number, "c1")
	cs, _ := e.s.Comments(ctx, i.ID)
	if len(cs) != 1 {
		t.Fatal("comment missing")
	}
	forbid("write user edits others' comment", e.s.EditComment(ctx, e.bob, rb, i.Number, cs[0].ID, "x"))
	forbid("write user deletes others' comment", e.s.DeleteComment(ctx, e.bob, rb, i.Number, cs[0].ID))
	if err := e.s.EditComment(ctx, e.carol, rc, i.Number, cs[0].ID, "c1b"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.DeleteComment(ctx, e.owner, e.rp, i.Number, cs[0].ID); err != nil { // admin
		t.Fatal(err)
	}
	if err := e.s.DeleteComment(ctx, e.owner, e.rp, other.Number, cs[0].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("comment of another issue: %v", err)
	}

	// archived: read-only for everyone, even the owner
	if err := e.rs.SetArchived(ctx, e.rp, true); err != nil {
		t.Fatal(err)
	}
	ra := e.view(e.owner)
	forbid("create archived", func() error { _, err := e.s.Create(ctx, e.owner, ra, "x", ""); return err }())
	forbid("comment archived", e.s.AddComment(ctx, e.owner, ra, i.Number, "x"))
	forbid("close archived", e.s.Reopen(ctx, e.owner, ra, i.Number))
	// issues disabled
	if err := e.rs.SetArchived(ctx, e.rp, false); err != nil {
		t.Fatal(err)
	}
	off := e.view(e.owner)
	off.IssuesEnabled = false
	forbid("create disabled", func() error { _, err := e.s.Create(ctx, e.owner, off, "x", ""); return err }())
}

func TestMarkdown(t *testing.T) {
	for _, c := range []struct{ in, want, not string }{
		{"**hi** <script>alert(1)</script>", "<strong>hi</strong>", "<script"},
		{"[x](javascript:alert(1))", "", "javascript:"},
		{"<img src=x onerror=alert(1)>", "", "onerror"},
		{"see #12 and a#3 and `#4` and #5x", `<a href="/o/r/issues/12" rel="nofollow">#12</a>`, `issues/3"`},
	} {
		got := string(RenderMarkdownIn(c.in, "/o/r/issues"))
		if !strings.Contains(got, c.want) || c.not != "" && strings.Contains(got, c.not) {
			t.Errorf("%q -> %s", c.in, got)
		}
	}
	got := string(RenderMarkdownIn("see #12 and a#3 and `#4` and #5x", "/o/r/issues"))
	for _, bad := range []string{`issues/3"`, `issues/4"`, `issues/5`} {
		if strings.Contains(got, bad) {
			t.Errorf("linked %s in %s", bad, got)
		}
	}
	if strings.Contains(string(RenderMarkdown("#12")), "<a") {
		t.Error("RenderMarkdown must not link refs")
	}
}

func TestMarkdownGFM(t *testing.T) {
	for _, c := range []struct{ in, want, not string }{
		{"| a | b |\n|:-:|--:|\n| 1 | 2 |", `<table>`, ""},
		{"| a | b |\n|:-:|--:|\n| 1 | 2 |", `align="center"`, "style"},
		{"~~gone~~", "<del>gone</del>", ""},
		{"- [x] done\n- [ ] todo", `type="checkbox"`, "<script"},
		{"- [x] done", `disabled`, ""},
		{"<input type=text onfocus=alert(1) autofocus>", "", "onfocus"},
		{"<input type=checkbox onclick=alert(1)>", "", "onclick"},
		{"<td style=\"x\" align=\"javascript:1\">", "", "style"},
		{"<table><tr><td style=\"background:url(x)\">x</td></tr></table>", "", "style"},
	} {
		got := string(RenderMarkdown(c.in))
		if !strings.Contains(got, c.want) || c.not != "" && strings.Contains(got, c.not) {
			t.Errorf("%q -> %s", c.in, got)
		}
		if !strings.HasPrefix(got, `<div class="markdown-body">`) {
			t.Errorf("not wrapped: %s", got)
		}
	}
}
