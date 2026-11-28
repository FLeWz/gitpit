// Package api serves the runner protocol (docs/RUNNER-PROTOCOL.md) under /api/v1.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gitpit/internal/ci"
	"gitpit/internal/runnerclient"
	"gitpit/internal/settings"
)

type API struct {
	CI   *ci.Store
	Wait time.Duration // long-poll limit; 0 = 30 s
}

// Routes registers the protocol endpoints on mux.
func (a *API) Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/runners/register", a.register)
	mux.HandleFunc("POST /api/v1/jobs/request", a.runner(a.request))
	mux.HandleFunc("PATCH /api/v1/jobs/{id}", a.runner(a.patchJob))
	mux.HandleFunc("PATCH /api/v1/jobs/{id}/trace", a.runner(a.patchTrace))
	mux.HandleFunc("POST /api/v1/jobs/{id}/artifacts", a.runner(a.postArtifacts))
	mux.HandleFunc("GET /api/v1/jobs/{id}/artifacts/{dep}", a.runner(a.getArtifacts))
}

// fail maps store errors to status codes; details of unexpected errors stay in the log (never tokens).
func fail(w http.ResponseWriter, err error) {
	var rng *ci.ErrRange
	switch {
	case errors.As(err, &rng):
		w.Header().Set("Range", fmt.Sprintf("0-%d", max(rng.Have-1, 0)))
		http.Error(w, "range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
	case errors.Is(err, ci.ErrNotFound):
		http.Error(w, "not found", http.StatusNotFound)
	case errors.Is(err, ci.ErrConflict):
		http.Error(w, "job does not belong to this runner", http.StatusConflict)
	case errors.Is(err, ci.ErrBadToken):
		http.Error(w, "invalid token", http.StatusForbidden)
	case errors.Is(err, ci.ErrInvalid):
		http.Error(w, strings.TrimPrefix(err.Error(), "ci: invalid input: "), http.StatusBadRequest)
	default:
		slog.Error("runner api", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (a *API) register(w http.ResponseWriter, r *http.Request) {
	var in runnerclient.Registration
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	tok, err := a.CI.Register(r.Context(), in.RegistrationToken, in.Name, in.Tags, in.Executors, in.Version)
	if err != nil {
		fail(w, err) // bad registration token => 403
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"runner_token": tok})
}

// runner authenticates the runner token (Authorization: Bearer ...); unknown => 401.
func (a *API) runner(h func(http.ResponseWriter, *http.Request, *ci.Runner)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || tok == "" {
			http.Error(w, "runner token required", http.StatusUnauthorized)
			return
		}
		rn, err := a.CI.AuthRunner(r.Context(), tok)
		if errors.Is(err, ci.ErrBadToken) {
			http.Error(w, "invalid runner token", http.StatusUnauthorized)
			return
		}
		if err != nil {
			fail(w, err)
			return
		}
		h(w, r, rn)
	}
}

func jobID(r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	return id, err == nil && id > 0
}

func (a *API) request(w http.ResponseWriter, r *http.Request, rn *ci.Runner) {
	wait := a.Wait
	if wait == 0 {
		wait = 30 * time.Second
	}
	c, err := a.CI.WaitClaim(r.Context(), rn, wait)
	if err != nil {
		if r.Context().Err() == nil {
			fail(w, err)
		}
		return
	}
	if c == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	p, err := a.payload(r, c)
	if err != nil {
		// Never leave a claimed job running with nobody working on it.
		one := -1
		a.CI.ReportStatus(r.Context(), rn.ID, c.Job.ID, ci.Failed, &one)
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// payload builds the job payload: resolved scripts, secrets, clone URL carrying the job token.
func (a *API) payload(r *http.Request, c *ci.Claim) (*runnerclient.JobPayload, error) {
	ctx, j := r.Context(), c.Job
	env, err := a.CI.BuildEnv(ctx, j, c.Token)
	if err != nil {
		return nil, err
	}
	deps, err := a.CI.Dependencies(ctx, j)
	if err != nil {
		return nil, err
	}
	set, err := settings.Get(ctx, a.CI.DB) // instance-wide per-job limits
	if err != nil {
		return nil, err
	}
	dind, err := a.CI.DockerInDocker(ctx, j)
	if err != nil {
		return nil, err
	}
	sp := j.Spec
	p := &runnerclient.JobPayload{DockerInDocker: dind,
		ID: j.ID, Executor: j.Executor, Tags: j.Tags, Image: j.Image,
		BeforeScript: sp.BeforeScript, Script: sp.Script, AfterScript: sp.AfterScript,
		Variables: env.Vars, SecretValues: env.Secrets, CloneURL: env.CloneURL, Ref: env.Ref, SHA: env.SHA,
		ProjectPath: env.ProjectPath, TimeoutSeconds: j.TimeoutSeconds,
		MemoryBytes: int64(set.CIJobMemoryMB) << 20, CPUs: float64(set.CIJobCPUs),
		Cache:         runnerclient.JobCache{Key: sp.CacheKey, Paths: sp.CachePaths},
		ArtifactPaths: sp.ArtifactPaths, Dependencies: deps,
	}
	for _, s := range sp.Services {
		p.Services = append(p.Services, runnerclient.JobService{Image: s})
	}
	return p, nil
}

func (a *API) patchJob(w http.ResponseWriter, r *http.Request, rn *ci.Runner) {
	id, ok := jobID(r, "id")
	var in struct {
		Status   string `json:"status"`
		ExitCode *int   `json:"exit_code"`
	}
	if !ok || json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	cancel, err := a.CI.ReportStatus(r.Context(), rn.ID, id, in.Status, in.ExitCode)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"cancel": cancel})
}

var rangeRe = regexp.MustCompile(`^bytes (\d+)-(\d+)/(\*|\d+)$`)

func (a *API) patchTrace(w http.ResponseWriter, r *http.Request, rn *ci.Runner) {
	id, ok := jobID(r, "id")
	m := rangeRe.FindStringSubmatch(r.Header.Get("Content-Range"))
	if !ok || m == nil {
		http.Error(w, "valid Content-Range required", http.StatusBadRequest)
		return
	}
	start, _ := strconv.ParseInt(m[1], 10, 64)
	end, _ := strconv.ParseInt(m[2], 10, 64)
	const maxChunk = 1 << 20
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxChunk))
	if err != nil || int64(len(body)) != end-start+1 {
		http.Error(w, "body does not match Content-Range", http.StatusBadRequest)
		return
	}
	if err := a.CI.AppendTrace(r.Context(), rn.ID, id, start, body); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (a *API) postArtifacts(w http.ResponseWriter, r *http.Request, rn *ci.Runner) {
	id, ok := jobID(r, "id")
	if !ok {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "multipart/form-data required", http.StatusBadRequest)
		return
	}
	for {
		part, err := mr.NextPart()
		if err != nil {
			http.Error(w, `multipart field "file" required`, http.StatusBadRequest)
			return
		}
		if part.FormName() != "file" {
			continue
		}
		if err := a.CI.SaveArtifacts(r.Context(), rn.ID, id, part); err != nil {
			fail(w, err)
			return
		}
		w.WriteHeader(http.StatusCreated)
		return
	}
}

func (a *API) getArtifacts(w http.ResponseWriter, r *http.Request, rn *ci.Runner) {
	id, ok1 := jobID(r, "id")
	dep, ok2 := jobID(r, "dep")
	if !ok1 || !ok2 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	path, err := a.CI.DependencyArtifact(r.Context(), rn.ID, id, dep)
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	http.ServeFile(w, r, path)
}
