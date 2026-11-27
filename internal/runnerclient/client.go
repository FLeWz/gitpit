// Package runnerclient is the client side of the gitpit runner protocol (docs/RUNNER-PROTOCOL.md).
package runnerclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gitpit/internal/runner"
)

// Job statuses used on the wire.
const (
	StatusCreated  = "created"
	StatusPending  = "pending"
	StatusRunning  = "running"
	StatusSuccess  = "success"
	StatusFailed   = "failed"
	StatusCanceled = "canceled"
)

type Client struct {
	BaseURL string // e.g. https://git.example.com
	Token   string // runner token (not the registration token)
	HTTP    *http.Client
}

// HTTPError is a non-2xx answer. The body is truncated.
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("server returned %d: %s", e.Status, e.Body) }

// Retryable: 5xx, 429, 408. Network-level errors are not HTTPError and are retried too.
func (e *HTTPError) Retryable() bool {
	return e.Status >= 500 || e.Status == 429 || e.Status == 408
}

type Registration struct {
	RegistrationToken string   `json:"registration_token"`
	Name              string   `json:"name"`
	Tags              []string `json:"tags"`
	Executors         []string `json:"executors"`
	Version           string   `json:"version,omitempty"`
}

type JobService struct {
	Image string `json:"image"`
	Alias string `json:"alias,omitempty"`
}

type JobCache struct {
	Key   string   `json:"key"`
	Paths []string `json:"paths"`
}

// JobPayload is the answer of POST /api/v1/jobs/request.
type JobPayload struct {
	ID             int64             `json:"id"`
	Executor       string            `json:"executor"`
	Tags           []string          `json:"tags,omitempty"`
	Image          string            `json:"image"`
	Services       []JobService      `json:"services,omitempty"`
	BeforeScript   []string          `json:"before_script,omitempty"`
	Script         []string          `json:"script"`
	AfterScript    []string          `json:"after_script,omitempty"`
	Variables      map[string]string `json:"variables,omitempty"`
	SecretValues   []string          `json:"secret_values,omitempty"`
	CloneURL       string            `json:"clone_url"`
	Ref            string            `json:"ref"`
	SHA            string            `json:"sha"`
	ProjectPath    string            `json:"project_path"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
	MemoryBytes    int64             `json:"memory_bytes,omitempty"`
	CPUs           float64           `json:"cpus,omitempty"`
	Cache          JobCache          `json:"cache"`
	ArtifactPaths  []string          `json:"artifact_paths,omitempty"`
	Dependencies   []int64           `json:"dependencies,omitempty"` // job ids whose artifacts to download
	DockerInDocker bool              `json:"docker_in_docker,omitempty"`
}

// ToJob converts the payload; depZips are the downloaded dependency artifact files.
func (p *JobPayload) ToJob(depZips []string) *runner.Job {
	j := &runner.Job{
		ID: p.ID, Image: p.Image, Executor: p.Executor,
		Script:       append(append([]string{}, p.BeforeScript...), p.Script...),
		AfterScript:  p.AfterScript,
		Variables:    p.Variables,
		SecretValues: p.SecretValues,
		CloneURL:     p.CloneURL, Ref: p.Ref, SHA: p.SHA, ProjectPath: p.ProjectPath,
		Timeout:     time.Duration(p.TimeoutSeconds) * time.Second,
		MemoryBytes: p.MemoryBytes, CPUs: p.CPUs,
		Cache:               runner.Cache{Key: p.Cache.Key, Paths: p.Cache.Paths},
		ArtifactPaths:       p.ArtifactPaths,
		DependencyArtifacts: depZips,
		UseDockerInDocker:   p.DockerInDocker,
	}
	for _, s := range p.Services {
		j.Services = append(j.Services, runner.Service{Image: s.Image, Alias: s.Alias})
	}
	return j
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *Client) do(ctx context.Context, method, path, bearer string, body io.Reader, hdr map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, body)
	if err != nil {
		return nil, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // drop the URL from the message
		}
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, &HTTPError{Status: resp.StatusCode, Body: strings.TrimSpace(string(b))}
	}
	return resp, nil
}

func (c *Client) doJSON(ctx context.Context, method, path, bearer string, in, out any) (int, error) {
	var body io.Reader
	hdr := map[string]string{}
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
		hdr["Content-Type"] = "application/json"
	}
	resp, err := c.do(ctx, method, path, bearer, body, hdr)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if out != nil && resp.StatusCode != http.StatusNoContent {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode %s: %w", path, err)
		}
	}
	return resp.StatusCode, nil
}

// Register exchanges a registration token for a runner token and sets c.Token.
func (c *Client) Register(ctx context.Context, registrationToken, name string, tags, executors []string) (string, error) {
	var out struct {
		RunnerToken string `json:"runner_token"`
	}
	_, err := c.doJSON(ctx, "POST", "/api/v1/runners/register", "", Registration{
		RegistrationToken: registrationToken, Name: name, Tags: tags, Executors: executors,
	}, &out)
	if err != nil {
		return "", err
	}
	if out.RunnerToken == "" {
		return "", errors.New("register: empty runner_token")
	}
	c.Token = out.RunnerToken
	return out.RunnerToken, nil
}

// RequestJob long-polls (server holds ≤30 s). Returns nil, nil on 204.
func (c *Client) RequestJob(ctx context.Context) (*JobPayload, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	var p JobPayload
	code, err := c.doJSON(ctx, "POST", "/api/v1/jobs/request", c.Token, struct{}{}, &p)
	if err != nil {
		return nil, err
	}
	if code == http.StatusNoContent {
		return nil, nil
	}
	return &p, nil
}

// UpdateJob sets the status (and exit code for final states). It doubles as heartbeat.
// cancel=true means the server wants the job killed. A 409 HTTPError means the job
// is no longer assigned to this runner: treat as cancel too.
func (c *Client) UpdateJob(ctx context.Context, id int64, status string, exitCode *int) (cancel bool, err error) {
	in := struct {
		Status   string `json:"status"`
		ExitCode *int   `json:"exit_code,omitempty"`
	}{status, exitCode}
	var out struct {
		Cancel bool `json:"cancel"`
	}
	_, err = c.doJSON(ctx, "PATCH", "/api/v1/jobs/"+strconv.FormatInt(id, 10), c.Token, in, &out)
	return out.Cancel, err
}

// PatchTrace appends chunk at byte offset.
func (c *Client) PatchTrace(ctx context.Context, id int64, chunk []byte, offset int64) error {
	rng := fmt.Sprintf("bytes %d-%d/*", offset, offset+int64(len(chunk))-1)
	resp, err := c.do(ctx, "PATCH", "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/trace", c.Token,
		bytes.NewReader(chunk), map[string]string{"Content-Range": rng, "Content-Type": "text/plain"})
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// UploadArtifacts sends the zip file as multipart field "file".
func (c *Client) UploadArtifacts(ctx context.Context, id int64, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		part, err := mw.CreateFormFile("file", "artifacts.zip")
		if err == nil {
			_, err = io.Copy(part, f)
		}
		if err == nil {
			err = mw.Close()
		}
		pw.CloseWithError(err)
	}()
	resp, err := c.do(ctx, "POST", "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/artifacts", c.Token,
		pr, map[string]string{"Content-Type": mw.FormDataContentType()})
	pr.CloseWithError(errors.New("upload finished"))
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// DownloadDependencyArtifacts saves job depJobID's artifact zip into destDir and returns the path.
func (c *Client) DownloadDependencyArtifacts(ctx context.Context, id, depJobID int64, destDir string) (string, error) {
	resp, err := c.do(ctx, "GET", "/api/v1/jobs/"+strconv.FormatInt(id, 10)+"/artifacts/"+strconv.FormatInt(depJobID, 10), c.Token, nil, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	path := filepath.Join(destDir, fmt.Sprintf("dep-%d.zip", depJobID))
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		os.Remove(path)
		return "", err
	}
	return path, f.Close()
}

// Retry runs fn with exponential backoff (base, 2·base, … capped at max) until it succeeds,
// returns a permanent error (HTTP 4xx other than 408/429), or attempts run out (0 = until ctx ends).
func Retry(ctx context.Context, attempts int, base, max time.Duration, fn func() error) error {
	d := base
	for i := 1; ; i++ {
		err := fn()
		var he *HTTPError
		if err == nil || (errors.As(err, &he) && !he.Retryable()) || ctx.Err() != nil || (attempts > 0 && i >= attempts) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(d):
		}
		d = min(d*2, max)
	}
}
