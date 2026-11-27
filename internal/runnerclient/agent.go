package runnerclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gitpit/internal/runner"
)

// Agent polls for jobs and runs them on a fixed pool of workers.
type Agent struct {
	Client      *Client
	Executors   map[string]runner.Executor // only available ones
	Concurrency int
	WorkDir     string // scratch dir for dependency downloads
	ArtifactDir string // where executors leave <id>.zip (must match the docker executor's ArtifactDir)

	Heartbeat     time.Duration // default 20s
	FlushInterval time.Duration // default 1s
	BackoffBase   time.Duration // default 1s
	BackoffMax    time.Duration // default 60s
}

func (a *Agent) defaults() {
	for _, p := range []struct {
		d *time.Duration
		v time.Duration
	}{{&a.Heartbeat, 20 * time.Second}, {&a.FlushInterval, time.Second}, {&a.BackoffBase, time.Second}, {&a.BackoffMax, time.Minute}} {
		if *p.d == 0 {
			*p.d = p.v
		}
	}
	if a.Concurrency < 1 {
		a.Concurrency = 1
	}
}

// Run blocks until stop is canceled, then lets running jobs finish; cancelling kill aborts them.
func (a *Agent) Run(stop, kill context.Context) {
	a.defaults()
	var wg sync.WaitGroup
	for i := 0; i < a.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.worker(stop, kill)
		}()
	}
	wg.Wait()
}

func (a *Agent) worker(stop, kill context.Context) {
	delay := a.BackoffBase
	for stop.Err() == nil {
		p, err := a.Client.RequestJob(stop)
		if err != nil {
			if stop.Err() != nil {
				return
			}
			slog.Warn("job request failed", "err", err, "retry_in", delay)
			select {
			case <-stop.Done():
				return
			case <-time.After(delay):
			}
			delay = min(delay*2, a.BackoffMax)
			continue
		}
		delay = a.BackoffBase
		if p != nil {
			a.runJob(kill, p)
		}
	}
}

func (a *Agent) runJob(kill context.Context, p *JobPayload) {
	log := slog.With("job", p.ID)
	ex := a.Executors[p.Executor]
	ctx, cancel := context.WithCancel(kill)
	defer cancel()

	final := context.Background() // final reports must survive shutdown
	retry := func(fn func() error) error {
		c, cc := context.WithTimeout(final, 2*time.Minute)
		defer cc()
		return Retry(c, 0, a.BackoffBase, a.BackoffMax, fn)
	}

	tw := &traceWriter{c: a.Client, id: p.ID, retry: retry}
	flushDone := make(chan struct{})
	go func() { tw.loop(a.FlushInterval, flushDone) }()

	var serverCancel bool
	var mu sync.Mutex
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		t := time.NewTicker(a.Heartbeat)
		defer t.Stop()
		for {
			if c, err := a.Client.UpdateJob(ctx, p.ID, StatusRunning, nil); c || isConflict(err) {
				mu.Lock()
				serverCancel = true
				mu.Unlock()
				cancel()
				return
			} else if err != nil && ctx.Err() == nil {
				log.Warn("heartbeat failed", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()

	code, err := a.execute(ctx, p, ex, tw)

	cancel()
	<-hbDone
	close(flushDone)
	tw.flush(final)

	mu.Lock()
	canceled := serverCancel
	mu.Unlock()
	status := StatusSuccess
	switch {
	case canceled:
		status = StatusCanceled
	case err != nil || code != 0:
		status = StatusFailed
		if code == 0 {
			code = -1
		}
	}
	if status == StatusSuccess {
		if zip := filepath.Join(a.ArtifactDir, fmt.Sprintf("%d.zip", p.ID)); len(p.ArtifactPaths) > 0 && a.ArtifactDir != "" {
			if _, serr := os.Stat(zip); serr == nil {
				if uerr := retry(func() error { return a.Client.UploadArtifacts(final, p.ID, zip) }); uerr != nil {
					log.Error("artifact upload failed", "err", uerr)
				}
				os.Remove(zip)
			}
		}
	}
	if rerr := retry(func() error { _, e := a.Client.UpdateJob(final, p.ID, status, &code); return e }); rerr != nil {
		log.Error("final status report failed", "err", rerr)
	}
	log.Info("job finished", "status", status, "exit_code", code)
}

func (a *Agent) execute(ctx context.Context, p *JobPayload, ex runner.Executor, tw *traceWriter) (code int, err error) {
	job := p.ToJob(nil)
	secrets := append([]string{}, p.SecretValues...)
	if u := p.CloneURL; u != "" {
		secrets = append(secrets, u) // whole URL; docker also masks userinfo itself
	}
	mw := runner.NewMaskWriter(tw, secrets)
	defer mw.Flush()
	if ex == nil {
		err = fmt.Errorf("executor %q not available on this runner", p.Executor)
		mw.Write([]byte("ERROR: " + err.Error() + "\n"))
		return -1, err
	}
	dir, err := os.MkdirTemp(a.WorkDir, fmt.Sprintf("job-%d-", p.ID))
	if err != nil {
		return -1, err
	}
	defer os.RemoveAll(dir)
	for _, dep := range p.Dependencies {
		path, err := a.Client.DownloadDependencyArtifacts(ctx, p.ID, dep, dir)
		var he *HTTPError
		if errors.As(err, &he) && he.Status == http.StatusNotFound {
			continue // dependency produced no artifacts
		}
		if err != nil {
			return -1, fmt.Errorf("download artifacts of job %d: %w", dep, err)
		}
		job.DependencyArtifacts = append(job.DependencyArtifacts, path)
	}
	defer func() {
		if r := recover(); r != nil {
			code, err = -1, fmt.Errorf("executor panic: %v", r)
		}
	}()
	code, err = ex.Run(ctx, job, mw)
	if err != nil {
		mw.Write([]byte("\nERROR: " + err.Error() + "\n"))
	}
	return code, err
}

func isConflict(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && (he.Status == http.StatusConflict || he.Status == http.StatusNotFound)
}

// traceWriter buffers log output and ships it in order via PatchTrace.
type traceWriter struct {
	c     *Client
	id    int64
	retry func(func() error) error

	mu     sync.Mutex // guards buf
	buf    []byte
	sendMu sync.Mutex // serialises sends; guards offset
	offset int64
}

func (t *traceWriter) Write(p []byte) (int, error) {
	t.mu.Lock()
	t.buf = append(t.buf, p...)
	t.mu.Unlock()
	return len(p), nil
}

func (t *traceWriter) loop(every time.Duration, done <-chan struct{}) {
	tk := time.NewTicker(every)
	defer tk.Stop()
	for {
		select {
		case <-done:
			return
		case <-tk.C:
			t.send(context.Background(), 1)
		}
	}
}

// flush sends everything, retrying with backoff (final flush).
func (t *traceWriter) flush(ctx context.Context) { t.send(ctx, 0) }

const maxChunk = 1 << 20

func (t *traceWriter) send(ctx context.Context, attempts int) {
	t.sendMu.Lock()
	defer t.sendMu.Unlock()
	for {
		t.mu.Lock()
		n := min(len(t.buf), maxChunk)
		chunk := append([]byte(nil), t.buf[:n]...)
		t.mu.Unlock()
		if n == 0 {
			return
		}
		do := func() error { return t.c.PatchTrace(ctx, t.id, chunk, t.offset) }
		var err error
		if attempts == 0 {
			err = t.retry(do)
		} else {
			err = do()
		}
		if err != nil {
			slog.Warn("trace upload failed", "job", t.id, "err", err)
			return // keep the buffer; next tick retries the same offset
		}
		t.mu.Lock()
		t.buf = t.buf[n:]
		t.mu.Unlock()
		t.offset += int64(n)
	}
}

var _ io.Writer = (*traceWriter)(nil)

// AvailableExecutors keeps executors whose Available check passes; others get one warning.
func AvailableExecutors(ctx context.Context, cands []runner.Executor) map[string]runner.Executor {
	out := map[string]runner.Executor{}
	for _, e := range cands {
		c, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := e.Available(c)
		cancel()
		if err != nil {
			slog.Warn("executor unavailable, not advertising", "executor", e.Name(), "err", err)
			continue
		}
		out[e.Name()] = e
	}
	return out
}

// EnsureToken loads the stored runner token or registers once and stores it (0600).
func EnsureToken(ctx context.Context, c *Client, stateDir, regToken, name string, tags, execs []string) error {
	file := filepath.Join(stateDir, "runner-token")
	if b, err := os.ReadFile(file); err == nil && strings.TrimSpace(string(b)) != "" {
		c.Token = strings.TrimSpace(string(b))
		return nil
	}
	if regToken == "" {
		return errors.New("no stored runner token and no registration token given")
	}
	var tok string
	err := Retry(ctx, 0, time.Second, time.Minute, func() (err error) {
		tok, err = c.Register(ctx, regToken, name, tags, execs)
		if err != nil {
			slog.Warn("register failed", "err", err)
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("register: %w", err)
	}
	return os.WriteFile(file, []byte(tok+"\n"), 0o600)
}
