package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitpit/internal/runner"
	"gitpit/internal/runnerclient"
)

type fakeExec struct {
	name  string
	avail error
	run   func(ctx context.Context, j *runner.Job, log io.Writer) (int, error)
}

func (f *fakeExec) Name() string                    { return f.name }
func (f *fakeExec) Available(context.Context) error { return f.avail }
func (f *fakeExec) Run(ctx context.Context, j *runner.Job, log io.Writer) (int, error) {
	return f.run(ctx, j, log)
}

type fakeServer struct {
	*httptest.Server
	mu        sync.Mutex
	jobs      []runnerclient.JobPayload // queue
	trace     []byte
	ranges    []string
	statuses  []string
	exitCode  *int
	cancelHB  bool
	artifact  string
	requests  atomic.Int32
	failFirst atomic.Int32 // number of /jobs/request calls to fail with 500
}

func newFake(t *testing.T) *fakeServer {
	f := &fakeServer{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer rt" {
			w.WriteHeader(401)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.URL.Path == "/api/v1/jobs/request":
			f.requests.Add(1)
			if f.failFirst.Add(-1) >= 0 {
				w.WriteHeader(500)
				return
			}
			if len(f.jobs) == 0 {
				time.Sleep(20 * time.Millisecond)
				w.WriteHeader(204)
				return
			}
			j := f.jobs[0]
			f.jobs = f.jobs[1:]
			json.NewEncoder(w).Encode(j)
		case r.Method == "PATCH" && strings.HasSuffix(r.URL.Path, "/trace"):
			b, _ := io.ReadAll(r.Body)
			f.ranges = append(f.ranges, r.Header.Get("Content-Range"))
			f.trace = append(f.trace, b...)
			w.WriteHeader(202)
		case r.Method == "PATCH":
			var in struct {
				Status   string `json:"status"`
				ExitCode *int   `json:"exit_code"`
			}
			json.NewDecoder(r.Body).Decode(&in)
			f.statuses = append(f.statuses, in.Status)
			if in.ExitCode != nil {
				f.exitCode = in.ExitCode
			}
			json.NewEncoder(w).Encode(map[string]bool{"cancel": f.cancelHB && in.Status == "running"})
		case strings.HasSuffix(r.URL.Path, "/artifacts") && r.Method == "POST":
			file, _, _ := r.FormFile("file")
			b, _ := io.ReadAll(file)
			f.artifact = string(b)
			w.WriteHeader(201)
		case strings.Contains(r.URL.Path, "/artifacts/"):
			w.Write([]byte("DEP"))
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeServer) snapshot() (trace string, statuses []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return string(f.trace), append([]string{}, f.statuses...)
}

func newAgent(f *fakeServer, t *testing.T, ex ...runner.Executor) *Agent {
	m := map[string]runner.Executor{}
	for _, e := range ex {
		m[e.Name()] = e
	}
	return &Agent{
		Client: &runnerclient.Client{BaseURL: f.URL, Token: "rt"}, Executors: m, Concurrency: 1,
		WorkDir: t.TempDir(), ArtifactDir: t.TempDir(),
		Heartbeat: 10 * time.Millisecond, FlushInterval: 10 * time.Millisecond,
		BackoffBase: time.Millisecond, BackoffMax: 4 * time.Millisecond,
	}
}

func runUntil(t *testing.T, a *Agent, cond func() bool) {
	stop, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.Run(stop, context.Background()); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("agent did not shut down")
	}
	if !cond() {
		t.Fatal("condition not met")
	}
}

func TestFullJobFlowMasksAndUploads(t *testing.T) {
	f := newFake(t)
	f.jobs = []runnerclient.JobPayload{{ID: 5, Executor: "fake", Script: []string{"x"}, SecretValues: []string{"s3cret"},
		ArtifactPaths: []string{"out"}, Dependencies: []int64{2}}}
	var sawDep string
	ex := &fakeExec{name: "fake"}
	a := newAgent(f, t, ex)
	ex.run = func(ctx context.Context, j *runner.Job, log io.Writer) (int, error) {
		b, _ := os.ReadFile(j.DependencyArtifacts[0])
		sawDep = string(b)
		io.WriteString(log, "token is s3cret ok\n")
		os.WriteFile(filepath.Join(a.ArtifactDir, "5.zip"), []byte("ARTZIP"), 0o600)
		return 0, nil
	}
	runUntil(t, a, func() bool { _, s := f.snapshot(); return len(s) >= 2 })
	tr, st := f.snapshot()
	if tr != "token is [MASKED] ok\n" {
		t.Fatalf("trace %q", tr)
	}
	if st[0] != "running" || st[len(st)-1] != "success" || *f.exitCode != 0 {
		t.Fatalf("statuses %v", st)
	}
	if sawDep != "DEP" || f.artifact != "ARTZIP" {
		t.Fatalf("dep %q artifact %q", sawDep, f.artifact)
	}
}

func TestFailedJobAndTraceChunking(t *testing.T) {
	f := newFake(t)
	f.jobs = []runnerclient.JobPayload{{ID: 6, Executor: "fake"}}
	ex := &fakeExec{name: "fake"}
	ex.run = func(ctx context.Context, j *runner.Job, log io.Writer) (int, error) {
		io.WriteString(log, "one\n")
		time.Sleep(60 * time.Millisecond) // several flush ticks
		io.WriteString(log, "two\n")
		return 3, nil
	}
	runUntil(t, newAgent(f, t, ex), func() bool { _, s := f.snapshot(); return len(s) > 0 && s[len(s)-1] == "failed" })
	f.mu.Lock()
	defer f.mu.Unlock()
	if string(f.trace) != "one\ntwo\n" || len(f.ranges) < 2 || f.ranges[0] != "bytes 0-3/*" || *f.exitCode != 3 {
		t.Fatalf("trace %q ranges %v exit %v", f.trace, f.ranges, f.exitCode)
	}
}

func TestHeartbeatCancelKillsJob(t *testing.T) {
	f := newFake(t)
	f.cancelHB = true
	f.jobs = []runnerclient.JobPayload{{ID: 8, Executor: "fake"}}
	ex := &fakeExec{name: "fake", run: func(ctx context.Context, j *runner.Job, log io.Writer) (int, error) {
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-time.After(5 * time.Second):
			return 0, nil
		}
	}}
	runUntil(t, newAgent(f, t, ex), func() bool { _, s := f.snapshot(); return len(s) > 0 && s[len(s)-1] == "canceled" })
}

func TestUnavailableExecutorAndMissing(t *testing.T) {
	good := &fakeExec{name: "vm"}
	bad := &fakeExec{name: "docker", avail: errors.New("no socket")}
	got := availableExecutors(context.Background(), []runner.Executor{bad, good})
	if len(got) != 1 || got["vm"] == nil {
		t.Fatalf("got %v", got)
	}
	f := newFake(t)
	f.jobs = []runnerclient.JobPayload{{ID: 9, Executor: "docker"}}
	runUntil(t, newAgent(f, t, good), func() bool {
		tr, s := f.snapshot()
		return len(s) > 0 && s[len(s)-1] == "failed" && strings.Contains(tr, "not available")
	})
}

func TestBackoffOnServerErrors(t *testing.T) {
	f := newFake(t)
	f.failFirst.Store(3)
	f.jobs = []runnerclient.JobPayload{{ID: 1, Executor: "fake"}}
	ex := &fakeExec{name: "fake", run: func(context.Context, *runner.Job, io.Writer) (int, error) { return 0, nil }}
	runUntil(t, newAgent(f, t, ex), func() bool { _, s := f.snapshot(); return len(s) > 0 && s[len(s)-1] == "success" })
	if f.requests.Load() < 4 {
		t.Fatalf("requests %d", f.requests.Load())
	}
}

func TestEnsureTokenRegistersOnce(t *testing.T) {
	var regs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		regs.Add(1)
		w.Write([]byte(`{"runner_token":"rt"}`))
	}))
	defer srv.Close()
	dir := t.TempDir()
	for i := 0; i < 2; i++ {
		c := &runnerclient.Client{BaseURL: srv.URL}
		if err := ensureToken(context.Background(), c, dir, "reg", "n", nil, []string{"docker"}); err != nil || c.Token != "rt" {
			t.Fatal(err, c.Token)
		}
	}
	if regs.Load() != 1 {
		t.Fatalf("registered %d times", regs.Load())
	}
	if fi, _ := os.Stat(filepath.Join(dir, "runner-token")); fi.Mode().Perm() != 0o600 {
		t.Fatal("token file perms")
	}
}
