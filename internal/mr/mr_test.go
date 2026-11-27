package mr_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitpit/internal/ci"
	"gitpit/internal/db"
	"gitpit/internal/mr"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

type fixture struct {
	t                       *testing.T
	ctx                     context.Context
	st                      *mr.Store
	repos                   *repo.Store
	rp                      *repo.Repo
	work                    string
	alice, bob, carol, dave *user.User // owner, writer, reader (public repo), reader
}

func newFixture(t *testing.T) *fixture {
	ctx := context.Background()
	pool := db.TestPool(t)
	f := &fixture{t: t, ctx: ctx, repos: &repo.Store{DB: pool, Root: t.TempDir()}, work: t.TempDir()}
	f.st = &mr.Store{DB: pool, Git: f.repos.Git}
	mk := func(n string) *user.User {
		u, err := user.Create(ctx, pool, n, n+"@x.test", "user", "h")
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	f.alice, f.bob, f.carol, f.dave = mk("alice"), mk("bob"), mk("carol"), mk("dave")
	rp, err := f.repos.Create(ctx, f.alice, "r", repo.CreateOpts{Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.repos.SetCollaborator(ctx, rp, "bob", "write"); err != nil {
		t.Fatal(err)
	}
	f.rp = f.as(f.alice)
	mg(t, f.work, "init", "-q", ".")
	f.commit("a.txt", "one\ntwo\nthree\n", "base")
	mg(t, f.work, "push", "-q", f.repos.Dir(f.rp), "HEAD:refs/heads/main")
	return f
}

// as reloads the repo with u's permission context.
func (f *fixture) as(u *user.User) *repo.Repo {
	rp, err := f.repos.Get(f.ctx, u, "alice", "r")
	if err != nil {
		f.t.Fatal(err)
	}
	return rp
}

func (f *fixture) commit(file, content, msg string) {
	os.WriteFile(filepath.Join(f.work, file), []byte(content), 0o644)
	mg(f.t, f.work, "add", ".")
	mg(f.t, f.work, "commit", "-q", "-m", msg)
}

// branch creates branch name from main with the given commits (file -> content, applied one commit each) and pushes it.
func (f *fixture) branch(name string, files ...[2]string) {
	mg(f.t, f.work, "fetch", "-q", f.repos.Dir(f.rp), "+refs/heads/main:refs/heads/basemain")
	mg(f.t, f.work, "checkout", "-q", "-B", name, "basemain")
	for _, c := range files {
		f.commit(c[0], c[1], "add "+c[0])
	}
	mg(f.t, f.work, "push", "-q", "-f", f.repos.Dir(f.rp), "HEAD:refs/heads/"+name)
}

func (f *fixture) tip(ref string) string {
	return strings.TrimSpace(mg(f.t, f.repos.Dir(f.rp), "rev-parse", ref))
}

func (f *fixture) open(source, title string) *mr.MR {
	f.t.Helper()
	m, err := f.st.Create(f.ctx, f.bob, f.as(f.bob), source, "main", title, "")
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

func TestMergeStrategies(t *testing.T) {
	f := newFixture(t)
	// feat1: 2 commits, merged with a merge commit
	f.branch("feat1", [2]string{"b.txt", "b\n"}, [2]string{"c.txt", "c\n"})
	m1 := f.open("feat1", "Add b and c")
	if m1.IID != 1 || m1.BaseSHA != f.tip("main") {
		t.Fatalf("m1: %+v", m1)
	}
	base := f.tip("main")
	rpw := f.as(f.bob)
	if err := f.st.Merge(f.ctx, f.bob, rpw, 1, mr.MergeOpts{Strategy: "merge", DeleteSource: true}); err != nil {
		t.Fatal(err)
	}
	tip := f.tip("main")
	if parents := strings.Fields(mg(t, f.repos.Dir(f.rp), "rev-list", "--parents", "-n1", tip)); len(parents) != 3 || parents[1] != base {
		t.Fatalf("merge commit parents: %v", parents)
	}
	m1, _ = f.st.Get(f.ctx, f.rp.ID, 1)
	if m1.State != "merged" || m1.MergeSHA != tip || m1.MergedBy != "bob" || m1.MergedAt == nil {
		t.Fatalf("merged MR: %+v", m1)
	}
	if out, _ := runGit(t, f.repos.Dir(f.rp), "rev-parse", "--verify", "-q", "refs/heads/feat1"); strings.TrimSpace(out) != "" {
		t.Fatal("source branch not deleted")
	}
	if !strings.Contains(mg(t, f.repos.Dir(f.rp), "show", "-s", "--format=%an <%ae>|%s", tip), "bob <bob@x.test>|Merge merge request !1: Add b and c") {
		t.Fatalf("merge commit ident/message: %s", mg(t, f.repos.Dir(f.rp), "show", "-s", "--format=%an <%ae>|%s", tip))
	}
	if err := f.st.Merge(f.ctx, f.bob, rpw, 1, mr.MergeOpts{}); err == nil {
		t.Fatal("merging a merged MR must fail")
	}

	// feat2 (squash): main now has the merge commit
	f.branch("feat2", [2]string{"d.txt", "d\n"}, [2]string{"e.txt", "e\n"})
	f.open("feat2", "Squash me")
	base = f.tip("main")
	if err := f.st.Merge(f.ctx, f.bob, f.as(f.bob), 2, mr.MergeOpts{Strategy: "squash"}); err != nil {
		t.Fatal(err)
	}
	tip = f.tip("main")
	if parents := strings.Fields(mg(t, f.repos.Dir(f.rp), "rev-list", "--parents", "-n1", tip)); len(parents) != 2 || parents[1] != base {
		t.Fatalf("squash parents: %v", parents)
	}
	if n := strings.TrimSpace(mg(t, f.repos.Dir(f.rp), "rev-list", "--count", base+".."+tip)); n != "1" {
		t.Fatalf("squash added %s commits", n)
	}
	if mg(t, f.repos.Dir(f.rp), "show", "-s", "--format=%s", tip) != "Squash me\n" || mg(t, f.repos.Dir(f.rp), "ls-tree", "--name-only", tip, "d.txt", "e.txt") != "d.txt\ne.txt\n" {
		t.Fatal("squash content/message")
	}

	// feat3 (rebase, strategy from the repo setting when not overridden): linear history, 2 new commits
	f.branch("feat3", [2]string{"f.txt", "f\n"}, [2]string{"g.txt", "g\n"})
	f.open("feat3", "Rebase me")
	// move main so the rebase really has to replay
	mg(t, f.work, "fetch", "-q", f.repos.Dir(f.rp), "+refs/heads/main:refs/heads/basemain")
	mg(t, f.work, "checkout", "-q", "-B", "side", "basemain")
	f.commit("side.txt", "s\n", "side")
	mg(t, f.work, "push", "-q", f.repos.Dir(f.rp), "HEAD:refs/heads/main")
	base = f.tip("main")
	if err := f.repos.UpdateSettings(f.ctx, f.rp, repo.Settings{Description: "", Visibility: "public", DefaultBranch: "main", MergeRequestsEnabled: true, IssuesEnabled: true, MRMergeStrategy: "rebase"}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Merge(f.ctx, f.bob, f.as(f.bob), 3, mr.MergeOpts{}); err != nil {
		t.Fatal(err)
	}
	tip = f.tip("main")
	if lines := strings.Fields(mg(t, f.repos.Dir(f.rp), "rev-list", "--min-parents=2", base+".."+tip)); len(lines) != 0 {
		t.Fatalf("rebase produced a merge commit")
	}
	if n := strings.TrimSpace(mg(t, f.repos.Dir(f.rp), "rev-list", "--count", base+".."+tip)); n != "2" {
		t.Fatalf("rebase added %s commits", n)
	}
	if mg(t, f.repos.Dir(f.rp), "ls-tree", "--name-only", tip, "f.txt", "g.txt", "side.txt") != "f.txt\ng.txt\nside.txt\n" {
		t.Fatal("rebase tree")
	}
	if m, _ := f.st.Get(f.ctx, f.rp.ID, 3); m.State != "merged" || m.MergeSHA != tip {
		t.Fatalf("MR 3: %+v", m)
	}
}

func TestMergeConflictAndGuards(t *testing.T) {
	f := newFixture(t)
	f.branch("x", [2]string{"a.txt", "one\nX\nthree\n"})
	f.branch("y", [2]string{"a.txt", "one\nY\nthree\n"})
	f.open("x", "X")
	f.open("y", "Y")
	rpw := f.as(f.bob)
	if err := f.st.Merge(f.ctx, f.bob, rpw, 1, mr.MergeOpts{Strategy: "merge"}); err != nil {
		t.Fatal(err)
	}
	before := f.tip("main")
	err := f.st.Merge(f.ctx, f.bob, rpw, 2, mr.MergeOpts{Strategy: "squash"})
	var ie user.InvalidError
	if !errors.As(err, &ie) || !strings.Contains(err.Error(), "conflicts in a.txt") {
		t.Fatalf("conflict error: %v", err)
	}
	if f.tip("main") != before {
		t.Fatal("target moved despite conflict")
	}
	if m, _ := f.st.Get(f.ctx, f.rp.ID, 2); m.State != "open" {
		t.Fatalf("conflicting MR state %s", m.State)
	}
	if err := f.st.Merge(f.ctx, f.bob, rpw, 2, mr.MergeOpts{Strategy: "bogus"}); !errors.As(err, &ie) {
		t.Fatalf("bad strategy: %v", err)
	}
	// web create guards
	for _, c := range []struct{ src, tgt, why string }{{"main", "main", "differ"}, {"nope", "main", "source branch"}, {"x", "nope", "target branch"}, {"y", "main", "already exists"}} {
		if _, err := f.st.Create(f.ctx, f.bob, rpw, c.src, c.tgt, "t", ""); err == nil || !strings.Contains(err.Error(), c.why) {
			t.Fatalf("create %v: %v", c, err)
		}
	}
	if _, err := f.st.Create(f.ctx, f.bob, rpw, "x", "main", " ", ""); err == nil { // x is merged into main => nothing to merge, title empty first
		t.Fatal("empty title accepted")
	}
}

func TestPermissionsAndLifecycle(t *testing.T) {
	f := newFixture(t)
	f.branch("feat", [2]string{"b.txt", "b\n"})
	f.branch("feat2", [2]string{"c.txt", "c\n"})
	forbidden := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, mr.ErrForbidden) {
			t.Fatalf("%s: want ErrForbidden, got %v", what, err)
		}
	}
	// anonymous may not open; a plain reader (carol) may open and comment
	_, err := f.st.Create(f.ctx, nil, f.as(nil), "feat", "main", "t", "")
	forbidden("anonymous create", err)
	m, err := f.st.Create(f.ctx, f.carol, f.as(f.carol), "feat", "main", "Carol's <b>change</b>", "body")
	if err != nil {
		t.Fatal(err)
	}
	rc, rd, rb := f.as(f.carol), f.as(f.dave), f.as(f.bob)
	if err := f.st.Comment(f.ctx, f.dave, rd, m.IID, mr.CommentIn{Body: "hello"}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Comment(f.ctx, f.dave, rd, m.IID, mr.CommentIn{Body: "inline", Path: "b.txt", Line: 1, Side: "new"}); err != nil {
		t.Fatal(err)
	}
	for _, in := range []mr.CommentIn{{Body: " "}, {Body: "x", Path: "b.txt", Line: 0, Side: "new"}, {Body: "x", Path: "b.txt", Line: 1, Side: "mid"}} {
		var ie user.InvalidError
		if err := f.st.Comment(f.ctx, f.dave, rd, m.IID, in); !errors.As(err, &ie) {
			t.Fatalf("comment %+v: %v", in, err)
		}
	}
	forbidden("anonymous comment", f.st.Comment(f.ctx, nil, f.as(nil), m.IID, mr.CommentIn{Body: "x"}))
	cs, _ := f.st.Comments(f.ctx, m.ID)
	if len(cs) != 2 || cs[1].Path != "b.txt" || cs[1].Line != 1 || cs[1].Side != "new" || cs[1].CommitSHA != m.HeadSHA || cs[0].Author != "dave" {
		t.Fatalf("comments: %+v", cs)
	}
	// readers can neither merge nor approve; they can't close someone else's MR
	forbidden("reader merge", f.st.Merge(f.ctx, f.carol, rc, m.IID, mr.MergeOpts{}))
	forbidden("reader approve", f.st.Approve(f.ctx, f.dave, rd, m.IID, true))
	forbidden("reader closes other's", f.st.SetClosed(f.ctx, f.dave, rd, m.IID, true))
	// the author can close/reopen their own; closed MRs can't be merged or approved
	if err := f.st.SetClosed(f.ctx, f.carol, rc, m.IID, true); err != nil {
		t.Fatal(err)
	}
	var ie user.InvalidError
	if err := f.st.Merge(f.ctx, f.bob, rb, m.IID, mr.MergeOpts{}); !errors.As(err, &ie) {
		t.Fatalf("merge closed: %v", err)
	}
	if err := f.st.SetClosed(f.ctx, f.carol, rc, m.IID, true); !errors.As(err, &ie) {
		t.Fatalf("double close: %v", err)
	}
	if err := f.st.SetClosed(f.ctx, f.bob, rb, m.IID, false); err != nil { // a writer may reopen
		t.Fatal(err)
	}
	// approvals: writer yes (idempotent), withdraw works, author's own no
	if err := f.st.Approve(f.ctx, f.bob, rb, m.IID, true); err != nil {
		t.Fatal(err)
	}
	f.st.Approve(f.ctx, f.bob, rb, m.IID, true)
	if g, _ := f.st.Get(f.ctx, f.rp.ID, m.IID); g.Approvals != 1 || g.Comments != 2 {
		t.Fatalf("counts: %+v", g)
	}
	if names, _ := f.st.Approvers(f.ctx, m.ID); len(names) != 1 || names[0] != "bob" {
		t.Fatalf("approvers %v", names)
	}
	f.st.Approve(f.ctx, f.bob, rb, m.IID, false)
	if g, _ := f.st.Get(f.ctx, f.rp.ID, m.IID); g.Approvals != 0 {
		t.Fatal("approval not withdrawn")
	}
	if err := f.st.Approve(f.ctx, f.carol, rc, m.IID, true); err == nil {
		t.Fatal("reader approved") // carol is only a reader
	}
	m2, _ := f.st.Create(f.ctx, f.bob, rb, "feat2", "main", "Bob's", "")
	var ie2 user.InvalidError
	if err := f.st.Approve(f.ctx, f.bob, rb, m2.IID, true); !errors.As(err, &ie2) {
		t.Fatalf("self approval: %v", err)
	}
	// timeline events were recorded
	cs, _ = f.st.Comments(f.ctx, m.ID)
	kinds := ""
	for _, c := range cs {
		kinds += c.Kind + ","
	}
	if kinds != "comment,comment,closed,reopened," {
		t.Fatalf("kinds %s", kinds)
	}

	// list: tabs, author filter, text search
	res, err := f.st.List(f.ctx, f.rp.ID, mr.Filter{})
	if err != nil || res.Open != 2 || len(res.MRs) != 2 || res.MRs[0].IID != 2 {
		t.Fatalf("list: %+v %v", res, err)
	}
	if res, _ = f.st.List(f.ctx, f.rp.ID, mr.Filter{Author: "carol"}); len(res.MRs) != 1 || res.MRs[0].Author != "carol" {
		t.Fatalf("author filter: %+v", res)
	}
	if res, _ = f.st.List(f.ctx, f.rp.ID, mr.Filter{Query: "change"}); len(res.MRs) != 1 || res.MRs[0].IID != 1 {
		t.Fatalf("search: %+v", res)
	}
	if err := f.st.Merge(f.ctx, f.bob, rb, 2, mr.MergeOpts{Strategy: "merge"}); err != nil {
		t.Fatal(err)
	}
	if res, _ = f.st.List(f.ctx, f.rp.ID, mr.Filter{State: "merged"}); len(res.MRs) != 1 || res.Open != 1 || res.Merged != 1 {
		t.Fatalf("merged tab: %+v", res)
	}

	// archived / MRs disabled: no mutations at all
	set := repo.Settings{Visibility: "public", DefaultBranch: "main", MergeRequestsEnabled: false, IssuesEnabled: true, MRMergeStrategy: "merge"}
	if err := f.repos.UpdateSettings(f.ctx, f.rp, set); err != nil {
		t.Fatal(err)
	}
	forbidden("disabled comment", f.st.Comment(f.ctx, f.bob, f.as(f.bob), m.IID, mr.CommentIn{Body: "x"}))
	forbidden("disabled merge", f.st.Merge(f.ctx, f.alice, f.as(f.alice), m.IID, mr.MergeOpts{}))
	if _, err := f.st.Get(f.ctx, f.rp.ID, m.IID); err != nil {
		t.Fatalf("existing MRs must stay readable: %v", err)
	}
	set.MergeRequestsEnabled = true
	f.repos.UpdateSettings(f.ctx, f.rp, set)
	f.repos.SetArchived(f.ctx, f.rp, true)
	forbidden("archived merge", f.st.Merge(f.ctx, f.alice, f.as(f.alice), m.IID, mr.MergeOpts{}))
}

// Web-created and updated MRs queue a merge_request_event pipeline; the server's trigger processing runs it.
func TestMRPipelineTrigger(t *testing.T) {
	f := newFixture(t)
	f.branch("ci", [2]string{".gitpit-ci.yml", "test:\n  script: [\"true\"]\n"})
	m := f.open("ci", "With CI")
	cs := ci.NewStore(f.st.DB, f.repos, "secret", "http://git.test")
	cs.ProcessTriggers(f.ctx)
	p, err := f.st.Pipeline(f.ctx, f.rp.ID, m.IID)
	if err != nil || p == nil || p.SHA != m.HeadSHA {
		t.Fatalf("pipeline: %+v %v", p, err)
	}
	// the branch moves: post-receive's SyncBranch moves the MR head and queues a second pipeline
	f.commit("more.txt", "m\n", "more")
	mg(t, f.work, "push", "-q", "-f", f.repos.Dir(f.rp), "HEAD:refs/heads/ci")
	if err := f.st.SyncBranch(f.ctx, f.as(f.alice), "ci"); err != nil {
		t.Fatal(err)
	}
	cs.ProcessTriggers(f.ctx)
	g, _ := f.st.Get(f.ctx, f.rp.ID, m.IID)
	p2, _ := f.st.Pipeline(f.ctx, f.rp.ID, m.IID)
	if g.HeadSHA == m.HeadSHA || p2 == nil || p2.ID == p.ID || p2.SHA != g.HeadSHA {
		t.Fatalf("head/pipeline after sync: %+v %+v", g, p2)
	}
	if cs2, _ := f.st.Comments(f.ctx, m.ID); len(cs2) != 1 || cs2[0].Kind != "updated" {
		t.Fatalf("events: %+v", cs2)
	}
}
