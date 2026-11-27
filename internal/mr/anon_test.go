package mr_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gitpit/internal/auth"
	"gitpit/internal/db"
	"gitpit/internal/githttp"
	"gitpit/internal/mr"
	"gitpit/internal/repo"
	"gitpit/internal/settings"
	"gitpit/internal/user"
)

var tokenRe = regexp.MustCompile(`EDIT TOKEN[^:]*: (\S+)`)

func TestAnonymousMergeRequestsEndToEnd(t *testing.T) {
	ctx := context.Background()
	pool := db.TestPool(t)
	store := &repo.Store{DB: pool, Root: t.TempDir()}
	h, err := githttp.New(store)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	dsn, _ := url.Parse(os.Getenv("GITPIT_TEST_DATABASE_URL"))
	q := dsn.Query()
	q.Set("search_path", pool.Config().ConnConfig.RuntimeParams["search_path"])
	dsn.RawQuery = q.Encode()
	t.Setenv("GITPIT_DATABASE_URL", dsn.String())
	t.Setenv("GITPIT_BIN", hookBinary(t))
	t.Setenv("GITPIT_BASE_URL", "http://git.test")

	alice, _ := user.Create(ctx, pool, "alice", "", "user", "h")
	bob, _ := user.Create(ctx, pool, "bob", "", "user", "h")
	tok, _ := auth.CreatePAT(ctx, pool, alice.ID, "t", []string{"repo:write"})
	rp, err := store.Create(ctx, alice, "r", repo.CreateOpts{Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	au, _ := url.Parse(srv.URL + "/alice/r.git")
	anon := au.String()
	au.User = url.UserPassword("alice", tok)
	authed := au.String()
	work := t.TempDir()
	mg(t, work, "init", "-q", ".")
	n := 0
	commit := func() {
		n++
		os.WriteFile(filepath.Join(work, "f"+string(rune('a'+n))+".txt"), []byte(strings.Repeat("x", n)+"\n"), 0o644)
		mg(t, work, "add", ".")
		mg(t, work, "commit", "-q", "-m", "change "+string(rune('a'+n)))
	}
	commit()
	mg(t, work, "push", authed, "HEAD:refs/heads/main")
	commit()
	st := &mr.Store{DB: pool, Git: store.Git}
	push := func(ref string, opts ...string) (string, error) {
		args := []string{"push", anon, "HEAD:" + ref}
		for _, o := range opts {
			args = append(args, "-o", o)
		}
		return runGit(t, work, args...)
	}
	good := func(opts ...string) string {
		t.Helper()
		out, err := push("refs/for/main", append([]string{"email=bob@example.com", "name=Bob", "title=Fix"}, opts...)...)
		if err != nil {
			t.Fatalf("anonymous push failed: %v\n%s", err, out)
		}
		return out
	}
	bad := func(what, ref string, want string, opts ...string) {
		t.Helper()
		out, err := push(ref, opts...)
		if err == nil || !strings.Contains(out, want) {
			t.Fatalf("%s: want failure containing %q, got err=%v\n%s", what, want, err, out)
		}
	}
	count := func() (c int) {
		pool.QueryRow(ctx, `SELECT count(*) FROM merge_requests WHERE repo_id=$1`, rp.ID).Scan(&c)
		return
	}
	setLimits := func(f func(*settings.Settings)) {
		s, _ := settings.Get(ctx, pool)
		f(&s)
		if err := settings.Save(ctx, pool, s); err != nil {
			t.Fatal(err)
		}
	}
	reload := func() { rp, _ = store.Get(ctx, alice, "alice", "r") }
	setRepo := func(on, moderation bool) {
		reload()
		if err := store.SetAnonymous(ctx, rp, on, moderation); err != nil {
			t.Fatal(err)
		}
	}

	// both switches are needed; every combination stays 401
	bad("both off", "refs/for/main", "could not read Username")
	if err := store.SetAnonymous(ctx, rp, true, false); err == nil {
		t.Fatal("repo switch must need the instance switch")
	}
	setLimits(func(s *settings.Settings) { s.AllowAnonymousMRs = true })
	bad("repo switch off", "refs/for/main", "could not read Username", "email=bob@example.com")
	setRepo(true, false)
	// private repo: rejected even with both flags set
	reload()
	if err := store.UpdateSettings(ctx, rp, repo.Settings{Visibility: "private", DefaultBranch: "main", MergeRequestsEnabled: true, IssuesEnabled: true, MRMergeStrategy: "merge"}); err != nil {
		t.Fatal(err)
	}
	bad("private repo", "refs/for/main", "could not read Username", "email=bob@example.com")
	if err := store.UpdateSettings(ctx, rp, repo.Settings{Visibility: "public", DefaultBranch: "main", MergeRequestsEnabled: false, IssuesEnabled: true, MRMergeStrategy: "merge"}); err != nil {
		t.Fatal(err)
	}
	bad("MRs off", "refs/for/main", "could not read Username", "email=bob@example.com")
	if err := store.UpdateSettings(ctx, rp, repo.Settings{Visibility: "public", DefaultBranch: "main", MergeRequestsEnabled: true, IssuesEnabled: true, MRMergeStrategy: "merge"}); err != nil {
		t.Fatal(err)
	}
	if count() != 0 {
		t.Fatal("rejected pushes created MRs")
	}

	// create: URL + token printed, token only stored hashed
	out := good()
	m := tokenRe.FindStringSubmatch(out)
	if m == nil || !strings.Contains(out, "merge request !1 created: http://git.test/alice/r/merge_requests/1") {
		t.Fatalf("no MR url / token in output:\n%s", out)
	}
	token := m[1]
	if len(token) != 43 { // 32 bytes base64url
		t.Fatalf("token %q", token)
	}
	mr1, err := st.Get(ctx, rp.ID, 1)
	if err != nil || mr1.Source != "anonymous" || mr1.AuthorID != nil || mr1.Author != "Bob" || mr1.AnonEmail != "bob@example.com" || mr1.State != "open" || mr1.Title != "Fix" {
		t.Fatalf("unexpected MR %+v %v", mr1, err)
	}
	var hash string
	pool.QueryRow(ctx, `SELECT edit_token_hash FROM merge_requests WHERE id=$1`, mr1.ID).Scan(&hash)
	sum := sha256.Sum256([]byte(token))
	var plain int
	pool.QueryRow(ctx, `SELECT count(*) FROM merge_requests WHERE title||description||anon_name||anon_email||topic||edit_token_hash LIKE '%'||$1||'%'`, token).Scan(&plain)
	if hash != hex.EncodeToString(sum[:]) || plain != 0 {
		t.Fatalf("token not stored hashed: hash=%q plaintext rows=%d", hash, plain)
	}
	// no pipeline is queued automatically (create)
	trig := func() (c int) {
		pool.QueryRow(ctx, `SELECT count(*) FROM pipeline_triggers WHERE mr_id IS NOT NULL`).Scan(&c)
		return
	}
	if trig() != 0 {
		t.Fatal("anonymous MR queued a pipeline trigger")
	}

	// update with the token: same MR, new head, no new token
	commit()
	head := strings.TrimSpace(mg(t, work, "rev-parse", "HEAD"))
	out = good("token=" + token)
	if !strings.Contains(out, "merge request !1 updated") || tokenRe.MatchString(out) {
		t.Fatalf("update output:\n%s", out)
	}
	if mr1, _ = st.Get(ctx, rp.ID, 1); mr1.HeadSHA != head || count() != 1 || trig() != 0 {
		t.Fatalf("update: head=%s count=%d triggers=%d", mr1.HeadSHA, count(), trig())
	}
	// wrong token: a new MR with its own token
	out = good("token=nope")
	if m2 := tokenRe.FindStringSubmatch(out); m2 == nil || m2[1] == token || !strings.Contains(out, "!2 created") {
		t.Fatalf("wrong token output:\n%s", out)
	}

	// input and ref whitelist
	commit()
	bad("missing email", "refs/for/main", "valid email is required", "title=x")
	bad("bad email", "refs/for/main", "valid email is required", "email=not-an-email")
	bad("bad email 2", "refs/for/main", "valid email is required", "email=Bob <b@example.com>")
	bad("unknown branch", "refs/for/nope", "unknown target branch", "email=bob@example.com")
	for _, c := range []struct{ what, ref string }{
		{"branch", "refs/heads/evil"}, {"main", "refs/heads/main"}, {"tag", "refs/tags/v1"}, {"mr ref", "refs/merge-requests/1/head"},
		// the http layer answers 401 for non-refs/for refs (git then asks for credentials); the hook is the second line of defence
	} {
		bad(c.what, c.ref, "could not read Username", "email=bob@example.com")
	}
	for _, c := range []struct{ spec, want string }{{":refs/heads/main", "could not read Username"}, {":refs/for/main", "cannot delete"}} {
		if out, err := runGit(t, work, "push", anon, c.spec); err == nil || !strings.Contains(out, c.want) {
			t.Fatalf("delete %s: err=%v\n%s", c.spec, err, out)
		}
	}
	if refs, _ := runGit(t, store.Dir(rp), "for-each-ref", "--format=%(refname)"); strings.Count(refs, "refs/heads/") != 1 || strings.Contains(refs, "refs/tags") || strings.Contains(refs, "refs/for") {
		t.Fatalf("refs changed by rejected pushes:\n%s", refs)
	}
	if count() != 2 {
		t.Fatalf("rejected pushes created MRs: %d", count())
	}

	// size limit: refused before anything is spooled
	setLimits(func(s *settings.Settings) { s.AnonMaxPushBytes = 2048 })
	rnd := make([]byte, 64<<10)
	for i := range rnd {
		rnd[i] = byte(i*i + i>>3 + i*7919>>5)
	}
	os.WriteFile(filepath.Join(work, "big.bin"), rnd, 0o644)
	mg(t, work, "add", ".")
	mg(t, work, "commit", "-q", "-m", "big")
	bad("size limit", "refs/for/main", "413", "email=bob@example.com")
	setLimits(func(s *settings.Settings) { s.AnonMaxPushBytes = 10 << 20 })
	if count() != 2 {
		t.Fatal("oversized push created an MR")
	}

	// per-IP limit (events: 2 so far)
	setLimits(func(s *settings.Settings) { s.AnonMaxPerIPHour = 3 })
	good()
	bad("per-IP limit", "refs/for/main", "too many anonymous merge requests from your address", "email=bob@example.com")
	setLimits(func(s *settings.Settings) { s.AnonMaxPerIPHour = 100 })

	// open-per-repo limit (3 open)
	setLimits(func(s *settings.Settings) { s.AnonMaxOpenPerRepo = 3 })
	bad("open limit", "refs/for/main", "too many open anonymous merge requests", "email=bob@example.com")
	setLimits(func(s *settings.Settings) { s.AnonMaxOpenPerRepo = 20 })

	// bans: email and IP, per repo
	reload()
	if err := st.SetBan(ctx, bob, rp, "email", "x@y.z", true); err != mr.ErrForbidden {
		t.Fatalf("non-admin ban: %v", err)
	}
	if err := st.SetBan(ctx, alice, rp, "email", "Banned@Example.com", true); err != nil {
		t.Fatal(err)
	}
	bad("banned email", "refs/for/main", "banned", "email=banned@example.com")
	// an update through a still-valid token is blocked for a banned IP too
	if err := st.SetBan(ctx, alice, rp, "ip", "127.0.0.1", true); err != nil {
		t.Fatal(err)
	}
	bad("banned ip", "refs/for/main", "banned", "email=ok@example.com")
	bad("banned ip update", "refs/for/main", "banned", "email=ok@example.com", "token="+token)
	if bans, _ := st.Bans(ctx, alice, rp); len(bans) != 2 {
		t.Fatalf("bans: %+v", bans)
	}
	st.SetBan(ctx, alice, rp, "ip", "127.0.0.1", false)
	st.SetBan(ctx, alice, rp, "email", "banned@example.com", false)
	good("email=banned@example.com")

	// moderation: new ones are pending_review, unlisted, hidden from readers, approved by a writer
	setRepo(true, true)
	out = good()
	if !strings.Contains(out, "waiting for a maintainer") {
		t.Fatalf("pending hint missing:\n%s", out)
	}
	pid := int64(count()) // iids are sequential: the newest MR
	pm, _ := st.Get(ctx, rp.ID, pid)
	if pm.State != "pending_review" {
		t.Fatalf("state %q", pm.State)
	}
	if res, _ := st.List(ctx, rp.ID, mr.Filter{}); res.Open != 4 {
		t.Fatalf("pending MR listed as open: %d", res.Open)
	}
	if err := st.Comment(ctx, bob, rp, pid, mr.CommentIn{Body: "hi"}); err != mr.ErrNotFound {
		t.Fatalf("reader commenting on pending: %v", err)
	}
	if _, err := st.Pending(ctx, bob, rp); err != mr.ErrForbidden {
		t.Fatalf("reader listing the queue: %v", err)
	}
	if err := st.Moderate(ctx, bob, rp, pid, true); err != mr.ErrForbidden {
		t.Fatalf("reader approving: %v", err)
	}
	if ps, err := st.Pending(ctx, alice, rp); err != nil || len(ps) != 1 {
		t.Fatalf("queue: %v %v", ps, err)
	}
	if err := st.Moderate(ctx, alice, rp, pid, true); err != nil {
		t.Fatal(err)
	}
	if pm, _ = st.Get(ctx, rp.ID, pid); pm.State != "open" {
		t.Fatalf("approve: %q", pm.State)
	}
	// reject deletes the MR and its head ref
	good()
	rid := int64(count())
	if err := st.Moderate(ctx, alice, rp, rid, false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Get(ctx, rp.ID, rid); err != mr.ErrNotFound {
		t.Fatalf("rejected MR still there: %v", err)
	}
	if refs, _ := runGit(t, store.Dir(rp), "for-each-ref", mr.HeadRef(rid)); strings.TrimSpace(refs) != "" {
		t.Fatalf("head ref of rejected MR kept: %s", refs)
	}

	// bulk: close, then delete (merged ones stay)
	if n, err := st.BulkAnonymous(ctx, alice, rp, false); err != nil || n < 4 {
		t.Fatalf("bulk close: %d %v", n, err)
	}
	if _, err := st.BulkAnonymous(ctx, bob, rp, true); err != mr.ErrForbidden {
		t.Fatalf("non-admin bulk: %v", err)
	}
	if n, err := st.BulkAnonymous(ctx, alice, rp, true); err != nil || n < 4 || count() != 0 {
		t.Fatalf("bulk delete: %d %v left=%d", n, err, count())
	}
	if trig() != 0 {
		t.Fatal("anonymous MRs queued pipeline triggers")
	}
}
