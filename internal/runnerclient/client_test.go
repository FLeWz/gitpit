package runnerclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestRegisterAndAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/runners/register":
			var in Registration
			json.NewDecoder(r.Body).Decode(&in)
			if r.Header.Get("Authorization") != "" || in.RegistrationToken != "reg" || in.Name != "r1" || len(in.Executors) != 1 {
				w.WriteHeader(403)
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"runner_token": "rt"})
		case "/api/v1/jobs/request":
			if r.Header.Get("Authorization") != "Bearer rt" {
				w.WriteHeader(401)
				return
			}
			w.WriteHeader(204)
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL}
	if _, err := c.Register(context.Background(), "bad", "r1", nil, []string{"docker"}); err == nil {
		t.Fatal("want error for bad token")
	}
	tok, err := c.Register(context.Background(), "reg", "r1", []string{"a"}, []string{"docker"})
	if err != nil || tok != "rt" || c.Token != "rt" {
		t.Fatalf("register: %q %v", tok, err)
	}
	if p, err := c.RequestJob(context.Background()); p != nil || err != nil {
		t.Fatalf("204 want nil,nil got %v %v", p, err)
	}
}

func TestJobFlowEndpoints(t *testing.T) {
	dir := t.TempDir()
	var gotRange, gotUpload string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/v1/jobs/request":
			json.NewEncoder(w).Encode(JobPayload{ID: 7, Executor: "docker", BeforeScript: []string{"a"}, Script: []string{"b"}, TimeoutSeconds: 60, Services: []JobService{{Image: "pg"}}})
		case r.Method == "PATCH" && r.URL.Path == "/api/v1/jobs/7":
			var in struct {
				Status   string
				ExitCode *int `json:"exit_code"`
			}
			json.NewDecoder(r.Body).Decode(&in)
			json.NewEncoder(w).Encode(map[string]bool{"cancel": in.Status == "running"})
		case r.URL.Path == "/api/v1/jobs/7/trace":
			gotRange = r.Header.Get("Content-Range")
			w.WriteHeader(202)
		case r.Method == "POST" && r.URL.Path == "/api/v1/jobs/7/artifacts":
			f, _, err := r.FormFile("file")
			if err != nil {
				w.WriteHeader(400)
				return
			}
			b, _ := io.ReadAll(f)
			gotUpload = string(b)
			w.WriteHeader(201)
		case r.URL.Path == "/api/v1/jobs/7/artifacts/3":
			w.Write([]byte("ZIPDATA"))
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "rt"}
	ctx := context.Background()

	p, err := c.RequestJob(ctx)
	if err != nil || p.ID != 7 {
		t.Fatalf("request: %v %v", p, err)
	}
	j := p.ToJob([]string{"/x.zip"})
	if len(j.Script) != 2 || j.Timeout != time.Minute || j.Services[0].Image != "pg" || j.DependencyArtifacts[0] != "/x.zip" {
		t.Fatalf("ToJob: %+v", j)
	}
	if cancel, err := c.UpdateJob(ctx, 7, StatusRunning, nil); err != nil || !cancel {
		t.Fatalf("heartbeat cancel: %v %v", cancel, err)
	}
	code := 0
	if cancel, err := c.UpdateJob(ctx, 7, StatusSuccess, &code); err != nil || cancel {
		t.Fatalf("final: %v %v", cancel, err)
	}
	if err := c.PatchTrace(ctx, 7, []byte("hello"), 10); err != nil || gotRange != "bytes 10-14/*" {
		t.Fatalf("trace: %v %q", err, gotRange)
	}
	zip := filepath.Join(dir, "a.zip")
	os.WriteFile(zip, []byte("PK-up"), 0o600)
	if err := c.UploadArtifacts(ctx, 7, zip); err != nil || gotUpload != "PK-up" {
		t.Fatalf("upload: %v %q", err, gotUpload)
	}
	path, err := c.DownloadDependencyArtifacts(ctx, 7, 3, dir)
	if b, _ := os.ReadFile(path); err != nil || string(b) != "ZIPDATA" {
		t.Fatalf("download: %v %q", err, b)
	}
}

func TestRetryBackoff(t *testing.T) {
	var n atomic.Int32
	err := Retry(context.Background(), 0, time.Millisecond, 4*time.Millisecond, func() error {
		if n.Add(1) < 4 {
			return &HTTPError{Status: 503}
		}
		return nil
	})
	if err != nil || n.Load() != 4 {
		t.Fatalf("transient: %v after %d", err, n.Load())
	}
	n.Store(0)
	err = Retry(context.Background(), 0, time.Millisecond, time.Millisecond, func() error { n.Add(1); return &HTTPError{Status: 403} })
	if err == nil || n.Load() != 1 {
		t.Fatalf("permanent must not retry: %v %d", err, n.Load())
	}
	n.Store(0)
	Retry(context.Background(), 3, time.Millisecond, time.Millisecond, func() error { n.Add(1); return &HTTPError{Status: 500} })
	if n.Load() != 3 {
		t.Fatalf("attempts: %d", n.Load())
	}
}
