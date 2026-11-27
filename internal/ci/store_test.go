package ci

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"gitpit/internal/db"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

type env struct {
	s     *Store
	r     *repo.Repo
	u     *user.User
	rn    *Runner
	token string // runner token
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@x.test"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit pushes a commit with the given files to branch main of the bare repo and returns its sha.
func (e *env) commit(t *testing.T, files map[string]string) string {
	t.Helper()
	work := t.TempDir()
	runGit(t, work, "init", "-q", "-b", "main")
	for p, c := range files {
		os.WriteFile(work+"/"+p, []byte(c), 0o644)
	}
	runGit(t, work, "add", "-A")
	runGit(t, work, "commit", "-q", "-m", "test commit")
	runGit(t, work, "push", "-q", e.s.Repos.Dir(e.r), "HEAD:refs/heads/main", "--force")
	return runGit(t, work, "rev-parse", "HEAD")
}

func setup(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	pool := db.TestPool(t)
	store := &repo.Store{DB: pool, Root: t.TempDir()}
	u, err := user.Create(ctx, pool, "alice", "", "user", "h")
	if err != nil {
		t.Fatal(err)
	}
	r, err := store.Create(ctx, u, "proj", repo.CreateOpts{DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	s := NewStore(pool, store, "test-secret", "http://git.test")
	reg, _, err := s.NewRegistrationToken(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := s.Register(ctx, reg, "r1", []string{"linux"}, []string{"docker"}, "v1")
	if err != nil {
		t.Fatal(err)
	}
	rn, err := s.AuthRunner(ctx, tok)
	if err != nil {
		t.Fatal(err)
	}
	return &env{s, r, u, rn, tok}
}

func (e *env) pipeline(t *testing.T, yml string) *Pipeline {
	t.Helper()
	sha := e.commit(t, map[string]string{ConfigFile: yml})
	p, err := e.s.CreatePipeline(context.Background(), e.r, "refs/heads/main", sha, "push", nil, e.u)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (e *env) statuses(t *testing.T, p *Pipeline) (map[string]string, string) {
	t.Helper()
	got, err := e.s.GetPipeline(context.Background(), e.r.ID, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, j := range got.Jobs {
		m[j.Name] = j.Status
	}
	return m, got.Status
}

// run claims the next job and reports a final status for it.
func (e *env) run(t *testing.T, final string) *JobRun {
	t.Helper()
	c, err := e.s.Claim(context.Background(), e.rn)
	if err != nil || c == nil {
		t.Fatalf("claim: %v %v", c, err)
	}
	if final != "" {
		code := 0
		if final == Failed {
			code = 1
		}
		if _, err := e.s.ReportStatus(context.Background(), e.rn.ID, c.Job.ID, final, &code); err != nil {
			t.Fatal(err)
		}
	}
	return c.Job
}

func want(t *testing.T, got map[string]string, pipe string, exp map[string]string, expPipe string) {
	t.Helper()
	for k, v := range exp {
		if got[k] != v {
			t.Errorf("job %s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
	if pipe != expPipe {
		t.Errorf("pipeline = %q, want %q", pipe, expPipe)
	}
}

func TestCreatePipelineFromRepo(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.s.SetVariable(ctx, e.r.ID, "PLAIN", "plainvalue", false, false)
	e.s.SetVariable(ctx, e.r.ID, "TOKEN", "s3cr3t-value", true, false)
	p := e.pipeline(t, `
stages: [build, test]
variables:
  GREETING: hello
  USES_SECRET: "x-$TOKEN-y"
build:
  stage: build
  image: alpine:3
  script: [echo $GREETING]
  artifacts: {paths: [out/]}
test:
  stage: test
  script: echo $CI_COMMIT_SHORT_SHA $PLAIN
`)
	got, err := e.s.GetPipeline(ctx, e.r.ID, p.ID)
	if err != nil || len(got.Jobs) != 2 {
		t.Fatalf("%v %+v", err, got)
	}
	want(t, map[string]string{got.Jobs[0].Name: got.Jobs[0].Status, got.Jobs[1].Name: got.Jobs[1].Status}, got.Status,
		map[string]string{"build": Pending, "test": Created}, Pending)
	b := got.Jobs[0]
	v := b.Spec.Variables
	for k, w := range map[string]string{"CI": "true", "CI_PIPELINE_SOURCE": "push", "CI_COMMIT_BRANCH": "main", "CI_COMMIT_REF_NAME": "main",
		"CI_PROJECT_PATH": "alice/proj", "CI_DEFAULT_BRANCH": "main", "CI_PROJECT_NAME": "proj", "CI_SERVER_URL": "http://git.test",
		"CI_COMMIT_MESSAGE": "test commit\n", "GREETING": "hello", "PLAIN": "plainvalue", "CI_PIPELINE_ID": "1", "CI_JOB_NAME": "build"} {
		if v[k] != w && !(k == "CI_PIPELINE_ID") && !(k == "CI_COMMIT_MESSAGE" && strings.TrimSpace(v[k]) == "test commit") {
			t.Errorf("var %s = %q, want %q", k, v[k], w)
		}
	}
	if strings.Contains(v["USES_SECRET"], "s3cr3t") || len(v["CI_COMMIT_SHA"]) != 40 || b.Image != "alpine:3" {
		t.Errorf("secret leaked into stored payload or sha missing: %v", v)
	}
	if b.Spec.ArtifactPaths[0] != "out/" || b.Executor != "docker" {
		t.Errorf("spec: %+v", b)
	}
	// triggers use the same path
	sha := got.SHA
	e.s.DB.Exec(ctx, `INSERT INTO pipeline_triggers (repo_id, ref, old_sha, new_sha) VALUES ($1,'refs/heads/main',$2,$3)`, e.r.ID, strings.Repeat("0", 40), sha)
	e.s.ProcessTriggers(ctx)
	list, total, err := e.s.ListPipelines(ctx, e.r.ID, 1)
	if err != nil || total != 2 || list[0].Source != "push" {
		t.Fatalf("after trigger: %v %d", err, total)
	}
	if st, _ := e.s.LatestStatus(ctx, e.r.ID, "main"); st != Pending {
		t.Errorf("latest = %q", st)
	}
	if n, _ := e.s.DB.Exec(ctx, `SELECT 1 FROM pipeline_triggers`); n.RowsAffected() != 0 {
		t.Error("trigger not consumed")
	}
}

func TestCreatePipelineErrors(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	sha := e.commit(t, map[string]string{"README": "x"})
	if _, err := e.s.CreatePipeline(ctx, e.r, "refs/heads/main", sha, "push", nil, nil); err != ErrNoPipeline {
		t.Fatalf("no config: %v", err)
	}
	p := e.pipeline(t, "build:\n  script: [a]\n  bogus_key: 1\n")
	if p.Status != Failed || !strings.Contains(p.Error, "bogus_key") {
		t.Fatalf("parse error should be recorded: %+v", p)
	}
	got, _ := e.s.GetPipeline(ctx, e.r.ID, p.ID)
	if got.Status != Failed || len(got.Jobs) != 0 {
		t.Fatalf("%+v", got)
	}
	// tag + manual run
	runGit(t, e.s.Repos.Dir(e.r), "tag", "v1", sha)
	m := e.commit(t, map[string]string{ConfigFile: "j:\n  script: [a]\n"})
	_ = m
	if _, err := e.s.RunManual(ctx, e.r, "nope", nil, e.u); err == nil {
		t.Error("unknown ref accepted")
	}
	if _, err := e.s.RunManual(ctx, e.r, "main", map[string]string{"CI_X": "1"}, e.u); err == nil {
		t.Error("CI_ variable accepted")
	}
	mp, err := e.s.RunManual(ctx, e.r, "main", map[string]string{"FOO": "bar"}, e.u)
	if err != nil || mp.Source != "web" {
		t.Fatalf("manual: %v %+v", err, mp)
	}
	g, _ := e.s.GetPipeline(ctx, e.r.ID, mp.ID)
	if g.Jobs[0].Spec.Variables["FOO"] != "bar" {
		t.Errorf("manual var missing: %v", g.Jobs[0].Spec.Variables)
	}
}

func TestSchedulerStagesFailureAllowFailure(t *testing.T) {
	e := setup(t)
	p := e.pipeline(t, `
stages: [a, b, c]
a1: {stage: a, script: [x]}
a2: {stage: a, script: [x], allow_failure: true}
b1: {stage: b, script: [x]}
cleanup: {stage: c, script: [x], when: on_failure}
fin: {stage: c, script: [x], when: always}
`)
	s, ps := e.statuses(t, p)
	want(t, s, ps, map[string]string{"a1": Pending, "a2": Pending, "b1": Created}, Pending)
	e.run(t, Success) // a1
	e.run(t, Failed)  // a2 (allowed)
	s, ps = e.statuses(t, p)
	want(t, s, ps, map[string]string{"a2": Failed, "b1": Pending}, Running)
	e.run(t, Failed) // b1 fails
	s, ps = e.statuses(t, p)
	want(t, s, ps, map[string]string{"b1": Failed, "cleanup": Pending, "fin": Pending}, Running)
	e.run(t, Success)
	e.run(t, Success)
	s, ps = e.statuses(t, p)
	want(t, s, ps, nil, Failed)

	// success path: on_failure skipped, pipeline success despite allowed failure
	p2 := e.pipeline(t, "stages: [a, c]\na1: {stage: a, script: [x], allow_failure: true}\nc1: {stage: c, script: [x], when: on_failure}\nc2: {stage: c, script: [x]}\n")
	e.run(t, Failed)
	s, ps = e.statuses(t, p2)
	want(t, s, ps, map[string]string{"a1": Failed, "c1": Skipped, "c2": Pending}, Running)
	e.run(t, Success)
	s, ps = e.statuses(t, p2)
	want(t, s, ps, map[string]string{"c2": Success}, Success)
}

func TestSchedulerNeedsAndManual(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	p := e.pipeline(t, `
stages: [build, test, deploy]
build: {stage: build, script: [x]}
slow: {stage: build, script: [x]}
fast: {stage: test, script: [x], needs: [build]}
all: {stage: test, script: [x]}
ship: {stage: deploy, script: [x], when: manual, allow_failure: false}
`)
	s, ps := e.statuses(t, p)
	want(t, s, ps, map[string]string{"build": Pending, "slow": Pending, "fast": Created, "ship": Manual}, Pending)
	b := e.run(t, Success)
	if b.Name != "build" {
		t.Fatal(b.Name)
	}
	s, _ = e.statuses(t, p)
	want(t, s, Pending, map[string]string{"fast": Pending, "all": Created, "slow": Pending}, Pending) // needs: fast runs before slow finishes
	e.run(t, Success)                                                                                 // slow
	e.run(t, Success)                                                                                 // fast
	e.run(t, Success)                                                                                 // all
	s, ps = e.statuses(t, p)
	want(t, s, ps, map[string]string{"ship": Manual}, Manual)
	var ship int64
	e.s.DB.QueryRow(ctx, `SELECT id FROM jobs WHERE name='ship'`).Scan(&ship)
	if err := e.s.PlayManualJob(ctx, ship); err != nil {
		t.Fatal(err)
	}
	e.run(t, Success)
	s, ps = e.statuses(t, p)
	want(t, s, ps, map[string]string{"ship": Success}, Success)

	// manual job cannot be played while earlier stages are unfinished
	p2 := e.pipeline(t, "stages: [a, b]\na: {stage: a, script: [x]}\nb: {stage: b, script: [x], when: manual}\n")
	var b2 int64
	e.s.DB.QueryRow(ctx, `SELECT id FROM jobs WHERE pipeline_id=$1 AND name='b'`, p2.ID).Scan(&b2)
	if err := e.s.PlayManualJob(ctx, b2); err == nil {
		t.Error("played early")
	}
}

func TestRetryAndCancel(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	p := e.pipeline(t, "stages: [a, b]\nflaky: {stage: a, script: [x], retry: 1}\nafter: {stage: b, script: [x]}\n")
	e.run(t, Failed) // auto retry
	s, ps := e.statuses(t, p)
	want(t, s, ps, map[string]string{"flaky": Pending, "after": Created}, Pending)
	j := e.run(t, Failed) // retries exhausted
	s, ps = e.statuses(t, p)
	want(t, s, ps, map[string]string{"flaky": Failed, "after": Skipped}, Failed)
	// manual retry brings back the skipped follower
	if err := e.s.RetryJob(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	s, ps = e.statuses(t, p)
	want(t, s, ps, map[string]string{"flaky": Pending, "after": Created}, Pending)
	e.run(t, Success)
	// cancel a running job: flag only, runner reports canceled
	c := e.run(t, "")
	if err := e.s.CancelJob(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	cancel, err := e.s.ReportStatus(ctx, e.rn.ID, c.ID, Running, nil)
	if err != nil || !cancel {
		t.Fatalf("heartbeat should carry cancel: %v %v", cancel, err)
	}
	if _, err := e.s.ReportStatus(ctx, e.rn.ID, c.ID, Canceled, nil); err != nil {
		t.Fatal(err)
	}
	s, ps = e.statuses(t, p)
	want(t, s, ps, map[string]string{"after": Canceled}, Canceled)
	// final status accepted once; wrong runner is a conflict
	if _, err := e.s.ReportStatus(ctx, e.rn.ID, c.ID, Success, nil); err != ErrConflict {
		t.Errorf("late update: %v", err)
	}
	if _, err := e.s.ReportStatus(ctx, e.rn.ID+99, c.ID, Running, nil); err != ErrConflict {
		t.Errorf("foreign runner: %v", err)
	}
	// pipeline cancel of a pending job is immediate
	p3 := e.pipeline(t, "j: {script: [x]}\n")
	if err := e.s.CancelPipeline(ctx, p3.ID); err != nil {
		t.Fatal(err)
	}
	s, ps = e.statuses(t, p3)
	want(t, s, ps, map[string]string{"j": Canceled}, Canceled)
	// RetryPipeline
	if err := e.s.RetryPipeline(ctx, p3.ID); err != nil {
		t.Fatal(err)
	}
	s, ps = e.statuses(t, p3)
	want(t, s, ps, map[string]string{"j": Pending}, Pending)
}

func TestRunnerLost(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.s.LostAfter = 50 * time.Millisecond
	p := e.pipeline(t, "plain: {script: [x]}\nretrying: {script: [x], retry: 1}\n")
	e.run(t, "")
	e.run(t, "")
	time.Sleep(120 * time.Millisecond)
	e.s.Tick(ctx)
	s, ps := e.statuses(t, p)
	want(t, s, ps, map[string]string{"plain": Failed, "retrying": Pending}, Running)
	var reason string
	e.s.DB.QueryRow(ctx, `SELECT failure_reason FROM jobs WHERE name='plain'`).Scan(&reason)
	if reason != "runner_lost" {
		t.Errorf("reason = %q", reason)
	}
	// a heartbeat from the lost runner is now a conflict
	var id int64
	e.s.DB.QueryRow(ctx, `SELECT id FROM jobs WHERE name='plain'`).Scan(&id)
	if _, err := e.s.ReportStatus(ctx, e.rn.ID, id, Running, nil); err != ErrConflict {
		t.Errorf("lost job heartbeat: %v", err)
	}
}

func TestClaimConcurrencyNoDoubleClaim(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	const jobs, workers = 40, 10
	var yml strings.Builder
	yml.WriteString("stages: [a]\n")
	for i := 0; i < jobs; i++ {
		yml.WriteString("j" + string(rune('a'+i/26)) + string(rune('a'+i%26)) + ": {stage: a, script: [x]}\n")
	}
	e.pipeline(t, yml.String())
	var mu sync.Mutex
	seen := map[int64]int{}
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				c, err := e.s.Claim(ctx, e.rn)
				if err != nil {
					t.Error(err)
					return
				}
				if c == nil {
					return
				}
				mu.Lock()
				seen[c.Job.ID]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(seen) != jobs {
		t.Fatalf("claimed %d distinct jobs, want %d", len(seen), jobs)
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("job %d claimed %d times", id, n)
		}
	}
}

func TestClaimMatching(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.pipeline(t, "needs_gpu: {script: [x], tags: [gpu]}\nvm_job: {script: [x], executor: vm}\nplain: {script: [x], tags: [linux]}\n")
	c, err := e.s.Claim(ctx, e.rn)
	if err != nil || c == nil || c.Job.Name != "plain" {
		t.Fatalf("got %+v %v", c, err)
	}
	if c, _ := e.s.Claim(ctx, e.rn); c != nil {
		t.Fatalf("runner without gpu/vm claimed %s", c.Job.Name)
	}
	// repo scoped runner only takes its own repo's jobs
	reg, _, _ := e.s.NewRegistrationToken(ctx, &e.r.ID)
	tok, _ := e.s.Register(ctx, reg, "scoped", []string{"gpu"}, []string{"docker"}, "")
	sr, _ := e.s.AuthRunner(ctx, tok)
	if c, _ := e.s.Claim(ctx, sr); c == nil || c.Job.Name != "needs_gpu" {
		t.Fatalf("scoped runner: %+v", c)
	}
	other, _ := e.s.Repos.Create(ctx, e.u, "other", repo.CreateOpts{DefaultBranch: "main"})
	if err := e.s.DeleteRunner(ctx, sr.ID, &other.ID); err != nil {
		t.Fatal(err)
	}
	if rs, _ := e.s.ListRunners(ctx, &e.r.ID); len(rs) != 1 {
		t.Errorf("foreign repo deleted our runner: %d", len(rs))
	}
}

func TestWaitClaimWakesOnNotify(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.s.listen(ctx)
	got := make(chan *Claim, 1)
	go func() {
		c, _ := e.s.WaitClaim(ctx, e.rn, 20*time.Second)
		got <- c
	}()
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	e.pipeline(t, "j: {script: [x]}\n")
	select {
	case c := <-got:
		if c == nil || time.Since(start) > 5*time.Second {
			t.Fatalf("claim %v after %v", c, time.Since(start))
		}
	case <-time.After(8 * time.Second):
		t.Fatal("long-poll was not woken")
	}
}

func TestVariablesEncryptionAndExposure(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	s := e.s
	for _, bad := range []string{"1X", "A-B", "CI_THING", ""} {
		if s.SetVariable(ctx, e.r.ID, bad, "value-long-enough", false, false) == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
	if s.SetVariable(ctx, e.r.ID, "SHORT", "abc", true, false) == nil {
		t.Error("short masked value accepted")
	}
	s.SetVariable(ctx, e.r.ID, "PLAIN", "visible", false, false)
	s.SetVariable(ctx, e.r.ID, "MASK", "mask-value-1", true, false)
	s.SetVariable(ctx, e.r.ID, "PROT", "prot-value-1", false, true)
	var raw []byte
	s.DB.QueryRow(ctx, `SELECT value_enc FROM ci_variables WHERE key='MASK'`).Scan(&raw)
	if strings.Contains(string(raw), "mask-value-1") || len(raw) < 12+16 {
		t.Fatal("value not encrypted")
	}
	if got, err := s.decrypt(raw); err != nil || got != "mask-value-1" {
		t.Fatalf("roundtrip: %q %v", got, err)
	}
	other := NewStore(s.DB, s.Repos, "different-secret", "http://x")
	if _, err := other.decrypt(raw); err == nil {
		t.Fatal("decrypted with the wrong secret")
	}
	list, _ := s.ListVariables(ctx, e.r.ID)
	if len(list) != 3 || list[0].Key != "MASK" || list[0].Value != "" || list[1].Value != "visible" {
		t.Fatalf("list: %+v", list)
	}
	s.SetVariable(ctx, e.r.ID, "PLAIN", "changed", false, false) // upsert
	if l, _ := s.ListVariables(ctx, e.r.ID); len(l) != 3 {
		t.Fatalf("upsert duplicated: %+v", l)
	}

	build := func(untrusted, prot bool) *JobEnv {
		var jid int64
		p := e.pipeline(t, "j: {script: [x], variables: {COMBO: \"$MASK/$PROT/$PLAIN\"}}\n")
		s.DB.Exec(ctx, `UPDATE pipelines SET untrusted=$2, protected_ref=$3 WHERE id=$1`, p.ID, untrusted, prot)
		s.DB.QueryRow(ctx, `SELECT id FROM jobs WHERE pipeline_id=$1`, p.ID).Scan(&jid)
		j, _ := s.GetJobByID(ctx, jid)
		env, err := s.BuildEnv(ctx, j, "tok123")
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	en := build(false, true)
	if en.Vars["MASK"] != "mask-value-1" || en.Vars["PROT"] != "prot-value-1" || en.Vars["COMBO"] != "mask-value-1/prot-value-1/changed" {
		t.Errorf("protected ref: %v", en.Vars)
	}
	if en.Vars["CI_JOB_TOKEN"] != "tok123" || !strings.Contains(en.CloneURL, "gitpit-ci-token:tok123@git.test/alice/proj.git") || en.Vars["CI_REPOSITORY_URL"] != en.CloneURL {
		t.Errorf("job token: %v %s", en.Vars["CI_JOB_TOKEN"], en.CloneURL)
	}
	if !contains(en.Secrets, "mask-value-1") || !contains(en.Secrets, "tok123") || contains(en.Secrets, "prot-value-1") {
		t.Errorf("secrets: %v", en.Secrets)
	}
	en = build(false, false) // not a protected ref
	if _, ok := en.Vars["PROT"]; ok || en.Vars["MASK"] != "mask-value-1" || en.Vars["COMBO"] != "mask-value-1//changed" {
		t.Errorf("unprotected ref: %v", en.Vars)
	}
	en = build(true, true) // anonymous MR: no secrets at all
	if en.Vars["MASK"] != "" || en.Vars["PROT"] != "" || en.Vars["COMBO"] != "//changed" || en.Vars["PLAIN"] != "changed" {
		t.Errorf("untrusted: %v", en.Vars)
	}
	for _, v := range en.Vars {
		if strings.Contains(v, "mask-value-1") || strings.Contains(v, "prot-value-1") || strings.Contains(v, "\x01") {
			t.Errorf("leak or placeholder: %q", v)
		}
	}
	if err := s.DeleteVariable(ctx, e.r.ID, "PLAIN"); err != nil {
		t.Fatal(err)
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func TestTraceMaskingOffsetsAndLogReader(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.s.SetVariable(ctx, e.r.ID, "MASK", "mask-value-1", true, false)
	e.pipeline(t, "j: {script: [x]}\n")
	j := e.run(t, "")
	app := func(start int64, s string) error {
		return e.s.AppendTrace(ctx, e.rn.ID, j.ID, start, []byte(s))
	}
	if err := app(0, "hello "); err != nil {
		t.Fatal(err)
	}
	if err := app(6, "pw=mask-value-1\n"); err != nil { // runner forgot to mask: server masks
		t.Fatal(err)
	}
	if err := app(6, "pw=mask-value-1\n"); err != nil { // idempotent retry
		t.Fatalf("retry: %v", err)
	}
	var re *ErrRange
	if err := app(100, "x"); !asRange(err, &re) || re.Have != 22 {
		t.Fatalf("gap: %v", err)
	}
	got, _ := e.s.LogReader(j.ID).ReadFrom(0, 1000)
	if string(got) != "hello pw=[MASKED]\n" {
		t.Fatalf("log = %q", got)
	}
	got, _ = e.s.LogReader(j.ID).ReadFrom(6, 3)
	if string(got) != "pw=" {
		t.Fatalf("offset read = %q", got)
	}
	if got, _ := e.s.LogReader(99999).ReadFrom(0, 10); len(got) != 0 {
		t.Fatal("missing log should read empty")
	}
	if err := e.s.AppendTrace(ctx, e.rn.ID+1, j.ID, 22, []byte("x")); err != ErrConflict {
		t.Fatalf("foreign runner: %v", err)
	}
}

func asRange(err error, out **ErrRange) bool {
	r, ok := err.(*ErrRange)
	*out = r
	return ok
}

func TestArtifactsAndCleanup(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	p := e.pipeline(t, "stages: [a, b]\nbuild: {stage: a, script: [x]}\nuse: {stage: b, script: [x]}\n")
	b := e.run(t, "")
	if err := e.s.SaveArtifacts(ctx, e.rn.ID, b.ID, strings.NewReader("zipdata")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.ReportStatus(ctx, e.rn.ID, b.ID, Success, nil); err != nil {
		t.Fatal(err)
	}
	u := e.run(t, "")
	deps, _ := e.s.Dependencies(ctx, u)
	if len(deps) != 1 || deps[0] != b.ID {
		t.Fatalf("deps %v", deps)
	}
	path, err := e.s.DependencyArtifact(ctx, e.rn.ID, u.ID, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); string(data) != "zipdata" {
		t.Fatal("content")
	}
	if _, err := e.s.DependencyArtifact(ctx, e.rn.ID, u.ID, u.ID); err != ErrNotFound {
		t.Errorf("non-dependency: %v", err)
	}
	_ = p
	e.s.CleanupOlderThan(ctx, time.Now().Add(-time.Hour)) // nothing is that old
	if _, ok := e.s.ArtifactFile(b.ID); !ok {
		t.Fatal("fresh artifact removed")
	}
	e.s.CleanupOlderThan(ctx, time.Now().Add(time.Hour))
	if _, ok := e.s.ArtifactFile(b.ID); ok {
		t.Fatal("old artifact kept")
	}
	if j, _ := e.s.GetJobByID(ctx, b.ID); j.HasArtifacts {
		t.Error("has_artifacts not cleared")
	}
}

func TestRegistrationTokens(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if _, err := e.s.Register(ctx, "nope", "x", nil, []string{"docker"}, ""); err != ErrBadToken {
		t.Errorf("bad token: %v", err)
	}
	reg, _, _ := e.s.NewRegistrationToken(ctx, &e.r.ID)
	if _, err := e.s.Register(ctx, reg, "x", nil, []string{"floppy"}, ""); err == nil {
		t.Error("bad executor accepted")
	}
	toks, _ := e.s.ListRegistrationTokens(ctx, &e.r.ID)
	if len(toks) != 1 {
		t.Fatal(toks)
	}
	if all, _ := e.s.ListRegistrationTokens(ctx, nil); len(all) != 1 { // instance token from setup
		t.Errorf("instance tokens: %v", all)
	}
	e.s.DeleteRegistrationToken(ctx, toks[0].ID, &e.r.ID)
	if _, err := e.s.Register(ctx, reg, "x", nil, []string{"docker"}, ""); err != ErrBadToken {
		t.Errorf("deleted token still works: %v", err)
	}
	if _, err := e.s.AuthRunner(ctx, "garbage"); err != ErrBadToken {
		t.Errorf("auth: %v", err)
	}
	if err := e.s.RemoveBuiltinRunners(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestJobTokenOnlyWhileRunning(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.pipeline(t, "j: {script: [x]}\n")
	c, _ := e.s.Claim(ctx, e.rn)
	if id, err := JobTokenRepo(ctx, e.s.DB, c.Token); err != nil || id != e.r.ID {
		t.Fatalf("running token: %d %v", id, err)
	}
	if _, err := JobTokenRepo(ctx, e.s.DB, "gpj_wrong"); err != ErrBadToken {
		t.Fatal("wrong token accepted")
	}
	e.s.ReportStatus(ctx, e.rn.ID, c.Job.ID, Success, nil)
	if _, err := JobTokenRepo(ctx, e.s.DB, c.Token); err != ErrBadToken {
		t.Fatal("token valid after job finished")
	}
}
