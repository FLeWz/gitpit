package ci

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5"
	"gopkg.in/yaml.v3"

	"gitpit/internal/registry"
)

// RegistryPush is the Gitpit extension `registry_push: {artifact: image.tar, image: [sub/path][:tag]}`
// (or a list of them): after the job succeeds the server imports the `docker save` / OCI tar from the
// job's artifacts into the repo's image registry. Tag defaults to $CI_COMMIT_SHORT_SHA.
type RegistryPush struct {
	Artifact string
	Image    string
}

// splitImage parses "[sub/path][:tag]"; an empty tag is returned as "".
func splitImage(s string) (sub, tag string, err error) {
	sub = s
	if i := strings.LastIndex(s, ":"); i >= 0 && !strings.Contains(s[i:], "/") {
		sub, tag = s[:i], s[i+1:]
	}
	if sub != "" {
		if _, _, _, ok := registry.ParseName("o/r/" + sub); !ok {
			return "", "", fmt.Errorf("invalid image path %q (lowercase letters, digits, . _ - and / only)", sub)
		}
	}
	if tag != "" && !registry.ValidTag(tag) {
		return "", "", fmt.Errorf("invalid image tag %q", tag)
	}
	return sub, tag, nil
}

func (r RegistryPush) expand(vars map[string]string) RegistryPush {
	r.Artifact, r.Image = expand(r.Artifact, vars), expand(r.Image, vars)
	if _, tag, _ := splitImage(r.Image); tag == "" {
		r.Image = strings.TrimSuffix(r.Image, ":") + ":" + vars["CI_COMMIT_SHORT_SHA"]
	}
	return r
}

func (p *parser) registryPush(n *yaml.Node, key string) []RegistryPush {
	n = deref(n)
	items := []*yaml.Node{n}
	if n.Kind == yaml.SequenceNode {
		items = n.Content
	}
	var out []RegistryPush
	for _, it := range items {
		var rp RegistryPush
		for _, e := range p.mapping(it, key) {
			switch e.k.Value {
			case "artifact":
				rp.Artifact = p.str(e.v, "registry_push:artifact")
			case "image":
				rp.Image = p.str(e.v, "registry_push:image")
			default:
				p.fail(e.k, e.k.Value, "unknown keyword in registry_push")
			}
		}
		if a := path.Clean(rp.Artifact); rp.Artifact == "" || path.IsAbs(a) || strings.HasPrefix(a, "..") {
			p.fail(it, "registry_push:artifact", "artifact must be a relative path of the image tar inside the job's artifacts")
		}
		if !strings.Contains(rp.Image, "$") { // variables are only known when planning
			if _, _, err := splitImage(rp.Image); err != nil {
				p.fail(it, "registry_push:image", "%v", err)
			}
		}
		out = append(out, rp)
	}
	return out
}

// registryHost is host[:port] of the base URL: what `docker login` and image names use.
func registryHost(base string) string {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return strings.TrimRight(base, "/")
	}
	return u.Host
}

// JobTokenInfo is JobTokenRepo plus whether the pipeline is untrusted (anonymous MR): the registry
// never lets those push.
func JobTokenInfo(ctx context.Context, db interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, token string) (repoID int64, untrusted bool, err error) {
	err = db.QueryRow(ctx, `SELECT j.repo_id, p.untrusted FROM jobs j JOIN pipelines p ON p.id=j.pipeline_id
		WHERE j.token_hash=$1 AND j.status='running'`, hashToken(token)).Scan(&repoID, &untrusted)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, ErrBadToken
	}
	return repoID, untrusted, err
}

// publishImages runs after a job succeeded: each registry_push entry is imported from the job's
// artifact zip. Outcomes (including failures) are appended to the job log; nothing is dropped silently.
func (s *Store) publishImages(ctx context.Context, jobID int64) {
	j, err := s.GetJobByID(ctx, jobID)
	if err != nil || len(j.Spec.RegistryPush) == 0 {
		return
	}
	logf := func(format string, a ...any) {
		os.MkdirAll(filepath.Dir(s.LogPath(jobID)), 0o755)
		f, err := os.OpenFile(s.LogPath(jobID), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			slog.Error("registry_push log", "err", err)
			return
		}
		fmt.Fprintf(f, "\n[gitpit] "+format+"\n", a...)
		f.Close()
	}
	fail := func(format string, a ...any) { logf("WARNING: registry_push: "+format, a...) }
	var untrusted bool
	if err := s.DB.QueryRow(ctx, `SELECT untrusted FROM pipelines WHERE id=$1`, j.PipelineID).Scan(&untrusted); err != nil {
		fail("%v", err)
		return
	}
	rp, err := s.Repos.GetByID(ctx, nil, j.RepoID)
	if err != nil {
		fail("%v", err)
		return
	}
	if untrusted || rp.Archived || rp.Importing() {
		fail("skipped: pipelines of anonymous merge requests, archived and importing repositories cannot publish images")
		return
	}
	zp, ok := s.ArtifactFile(jobID)
	if !ok {
		fail("the job produced no artifacts")
		return
	}
	zr, err := zip.OpenReader(zp)
	if err != nil {
		fail("cannot read artifacts: %v", err)
		return
	}
	defer zr.Close()
	for _, e := range j.Spec.RegistryPush {
		sub, tag, err := splitImage(e.Image)
		if err != nil {
			fail("%v", err)
			continue
		}
		var zf *zip.File
		for _, f := range zr.File {
			if path.Clean(f.Name) == path.Clean(e.Artifact) {
				zf = f
			}
		}
		switch {
		case zf == nil:
			fail("artifact %q not found in the job's artifacts", e.Artifact)
			continue
		case zf.UncompressedSize64 > maxArtifactBytes:
			fail("artifact %q is too large", e.Artifact)
			continue
		}
		digest, err := s.Registry.ImportImage(ctx, rp, func() (io.ReadCloser, error) { return zf.Open() }, sub, tag)
		if err != nil {
			fail("%s: %v", e.Artifact, err)
			continue
		}
		logf("registry_push: published %s/%s:%s (%s)", registryHost(s.BaseURL), strings.ToLower(rp.Owner+"/"+rp.Name+slashed(sub)), tag, digest)
	}
}

// DockerInDocker reports whether job j gets the privileged docker:dind service: the repo switch is on
// and the pipeline is trusted (anonymous merge requests never get a privileged container).
func (s *Store) DockerInDocker(ctx context.Context, j *JobRun) (on bool, err error) {
	err = s.DB.QueryRow(ctx, `SELECT r.docker_in_docker AND NOT p.untrusted FROM pipelines p JOIN repos r ON r.id=p.repo_id WHERE p.id=$1`, j.PipelineID).Scan(&on)
	return on, err
}

// SetDockerInDocker flips the per-repo switch (callers check that the actor is an instance admin).
func (s *Store) SetDockerInDocker(ctx context.Context, repoID int64, on bool) error {
	_, err := s.DB.Exec(ctx, `UPDATE repos SET docker_in_docker=$2 WHERE id=$1`, repoID, on)
	return err
}

func slashed(s string) string {
	if s == "" {
		return ""
	}
	return "/" + s
}
