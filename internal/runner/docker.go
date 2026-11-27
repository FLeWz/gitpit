package runner

import (
	"archive/tar"
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

type DockerConfig struct {
	Host          string  // empty = DOCKER_HOST / default socket
	CacheDir      string  // host dir for cache tars ("" = cache disabled)
	ArtifactDir   string  // host dir; artifacts land in <id>.zip ("" = disabled)
	HelperImage   string  // clone helper when the job image has no git; default alpine/git
	DefaultMemory int64   // used when job.MemoryBytes == 0; default 2 GiB
	DefaultCPUs   float64 // used when job.CPUs == 0; default 2
}

type Docker struct {
	cfg  DockerConfig
	once sync.Once
	cli  *client.Client
	err  error
}

func NewDocker(cfg DockerConfig) *Docker {
	if cfg.HelperImage == "" {
		cfg.HelperImage = "alpine/git"
	}
	if cfg.DefaultMemory == 0 {
		cfg.DefaultMemory = 2 << 30
	}
	if cfg.DefaultCPUs == 0 {
		cfg.DefaultCPUs = 2
	}
	return &Docker{cfg: cfg}
}

func (d *Docker) Name() string { return "docker" }

func (d *Docker) client() (*client.Client, error) {
	d.once.Do(func() {
		opts := []client.Opt{client.FromEnv, client.WithAPIVersionNegotiation()}
		if d.cfg.Host != "" {
			opts = append(opts, client.WithHost(d.cfg.Host))
		}
		d.cli, d.err = client.NewClientWithOpts(opts...)
	})
	return d.cli, d.err
}

func (d *Docker) Available(ctx context.Context) error {
	cli, err := d.client()
	if err != nil {
		return fmt.Errorf("docker client: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := cli.Ping(ctx); err != nil {
		return fmt.Errorf("docker daemon not reachable (is /var/run/docker.sock mounted?): %w", err)
	}
	return nil
}

// ---- pure builders (unit-tested) ----

func netName(id int64) string { return fmt.Sprintf("gitpit-job-%d", id) }

func workdir(j *Job) string { return "/builds/" + j.ProjectPath }

// shellCmd runs script with bash -e if present, else sh -e.
func shellCmd(script string) []string {
	return []string{"sh", "-c", `if command -v bash >/dev/null 2>&1; then exec bash -e -c "$0"; else exec sh -e -c "$0"; fi`, script}
}

const cloneScript = `git init -q . && git fetch -q --depth 20 "$CI_CLONE_URL" "${CI_REF:-HEAD}" && git checkout -q "${CI_COMMIT_SHA:-FETCH_HEAD}"`

// keepAlive keeps a container up so we can exec into it, whatever its image entrypoint is.
var keepAlive = []string{"sh", "-c", "while true; do sleep 3600; done"}

func jobEnv(j *Job) []string {
	m := map[string]string{
		"CI": "true", "CI_JOB_ID": fmt.Sprint(j.ID), "CI_COMMIT_SHA": j.SHA, "CI_REF": j.Ref,
		"CI_PROJECT_PATH": j.ProjectPath, "CI_PROJECT_DIR": workdir(j),
	}
	for k, v := range j.Variables {
		m[k] = v
	}
	if j.UseDockerInDocker {
		m["DOCKER_HOST"] = "tcp://docker:2375"
	}
	env := make([]string, 0, len(m))
	for k, v := range m {
		env = append(env, k+"="+v)
	}
	sort.Strings(env)
	return env
}

func serviceAlias(s Service) string {
	if s.Alias != "" {
		return s.Alias
	}
	n := s.Image
	if i := strings.LastIndex(n, "/"); i >= 0 {
		n = n[i+1:]
	}
	if i := strings.IndexAny(n, ":@"); i >= 0 {
		n = n[:i]
	}
	return n
}

// allServices appends the privileged dind service when the repo enabled docker-in-docker.
func allServices(j *Job) []Service {
	s := append([]Service(nil), j.Services...)
	if j.UseDockerInDocker {
		s = append(s, Service{Image: "docker:dind", Alias: "docker"})
	}
	return s
}

func labels(j *Job) map[string]string { return map[string]string{"gitpit.job": fmt.Sprint(j.ID)} }

func (d *Docker) jobConfig(j *Job, helper bool) (*container.Config, *container.HostConfig) {
	mem, cpus := j.MemoryBytes, j.CPUs
	if mem == 0 {
		mem = d.cfg.DefaultMemory
	}
	if cpus == 0 {
		cpus = d.cfg.DefaultCPUs
	}
	image := j.Image
	if helper {
		image = d.cfg.HelperImage
	}
	return &container.Config{
			Image: image, Entrypoint: keepAlive, Cmd: nil, Env: jobEnv(j), WorkingDir: workdir(j), Labels: labels(j),
		}, &container.HostConfig{
			Mounts:    []mount.Mount{{Type: mount.TypeVolume, Source: netName(j.ID) + "-src", Target: workdir(j)}},
			Resources: container.Resources{Memory: mem, NanoCPUs: int64(cpus * 1e9)},
		}
}

func serviceConfig(j *Job, s Service) (*container.Config, *container.HostConfig) {
	cfg := &container.Config{Image: s.Image, Labels: labels(j)}
	hc := &container.HostConfig{}
	if s.Image == "docker:dind" && j.UseDockerInDocker {
		hc.Privileged = true
		cfg.Env = []string{"DOCKER_TLS_CERTDIR="}
	}
	return cfg, hc
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func cacheFile(dir string, j *Job) string {
	return filepath.Join(dir, unsafeName.ReplaceAllString(j.ProjectPath+"__"+j.Cache.Key, "_")+".tar")
}

func checkPaths(paths []string) error {
	for _, p := range paths {
		c := path.Clean(p)
		if p == "" || path.IsAbs(c) || c == ".." || strings.HasPrefix(c, "../") {
			return fmt.Errorf("invalid path %q: must be relative and inside the project", p)
		}
	}
	return nil
}

func tarCmd(paths []string) []string {
	return append([]string{"sh", "-c", "tar -cf - -- $@", "sh"}, paths...) // unquoted $@ so sh expands globs
}

func tarToZip(r io.Reader, w io.Writer) error {
	zw := zip.NewWriter(w)
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if _, err := zw.Create(strings.TrimSuffix(h.Name, "/") + "/"); err != nil {
				return err
			}
		case tar.TypeReg:
			fh := &zip.FileHeader{Name: h.Name, Method: zip.Deflate}
			fh.SetMode(h.FileInfo().Mode())
			fh.Modified = h.ModTime
			ew, err := zw.CreateHeader(fh)
			if err != nil {
				return err
			}
			if _, err := io.Copy(ew, tr); err != nil {
				return err
			}
		}
	}
	return zw.Close()
}

func zipToTar(zipPath string, w io.Writer) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	tw := tar.NewWriter(w)
	for _, f := range zr.File {
		if err := checkPaths([]string{f.Name}); err != nil {
			return err
		}
		h, err := tar.FileInfoHeader(f.FileInfo(), "")
		if err != nil {
			return err
		}
		h.Name = f.Name
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if f.FileInfo().IsDir() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		_, err = io.Copy(tw, rc)
		rc.Close()
		if err != nil {
			return err
		}
	}
	return tw.Close()
}

// ---- run ----

type dockerRun struct {
	d       *Docker
	cli     *client.Client
	job     *Job
	log     io.Writer
	created []string // container names, for cleanup
	netMade bool
	volMade bool
}

func (d *Docker) Run(ctx context.Context, job *Job, log io.Writer) (code int, err error) {
	cli, err := d.client()
	if err != nil {
		return -1, fmt.Errorf("docker client: %w", err)
	}
	if err := checkPaths(append(append([]string{}, job.ArtifactPaths...), job.Cache.Paths...)); err != nil {
		return -1, err
	}
	secrets := append([]string{}, job.SecretValues...)
	if u, perr := url.Parse(job.CloneURL); perr == nil && u.User != nil {
		if pw, ok := u.User.Password(); ok {
			secrets = append(secrets, pw)
		}
		secrets = append(secrets, u.User.Username())
	}
	mw := NewMaskWriter(log, secrets)
	defer mw.Flush()

	if job.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, job.Timeout)
		defer cancel()
	}
	r := &dockerRun{d: d, cli: cli, job: job, log: mw}
	defer r.cleanup() // runs on error, cancel and panic
	code, err = r.run(ctx)
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return -1, fmt.Errorf("job timed out after %s", job.Timeout)
		}
		return -1, ctx.Err()
	}
	return code, err
}

func (r *dockerRun) cleanup() {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for _, n := range r.created {
		_ = r.cli.ContainerRemove(ctx, n, container.RemoveOptions{Force: true, RemoveVolumes: true})
	}
	if r.netMade {
		_ = r.cli.NetworkRemove(ctx, netName(r.job.ID))
	}
	if r.volMade {
		_ = r.cli.VolumeRemove(ctx, netName(r.job.ID)+"-src", true)
	}
}

func (r *dockerRun) pull(ctx context.Context, ref string) error {
	if _, err := r.cli.ImageInspect(ctx, ref); err == nil {
		return nil // pull policy: if-not-present
	}
	fmt.Fprintf(r.log, "Pulling image %s\n", ref)
	rc, err := r.cli.ImagePull(ctx, ref, image.PullOptions{})
	if err != nil {
		return fmt.Errorf("pull %s: %w", ref, err)
	}
	defer rc.Close()
	_, err = io.Copy(io.Discard, rc)
	return err
}

func (r *dockerRun) start(ctx context.Context, name, image string, cfg *container.Config, hc *container.HostConfig, aliases []string) error {
	if err := r.pull(ctx, image); err != nil {
		return err
	}
	nc := &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
		netName(r.job.ID): {Aliases: aliases},
	}}
	hc.NetworkMode = container.NetworkMode(netName(r.job.ID))
	r.created = append(r.created, name) // before create: force-remove of a missing name is harmless
	if _, err := r.cli.ContainerCreate(ctx, cfg, hc, nc, nil, name); err != nil {
		return fmt.Errorf("create %s: %w", name, err)
	}
	return r.cli.ContainerStart(ctx, name, container.StartOptions{})
}

func (r *dockerRun) exec(ctx context.Context, ctr string, cmd, env []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	ex, err := r.cli.ContainerExecCreate(ctx, ctr, container.ExecOptions{
		Cmd: cmd, Env: env, WorkingDir: workdir(r.job),
		AttachStdin: stdin != nil, AttachStdout: true, AttachStderr: true,
	})
	if err != nil {
		return -1, fmt.Errorf("exec create: %w", err)
	}
	att, err := r.cli.ContainerExecAttach(ctx, ex.ID, container.ExecAttachOptions{})
	if err != nil {
		return -1, fmt.Errorf("exec attach: %w", err)
	}
	defer att.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			att.Close() // unblocks StdCopy on cancel
		case <-done:
		}
	}()
	if stdin != nil {
		go func() { _, _ = io.Copy(att.Conn, stdin); _ = att.CloseWrite() }()
	}
	if _, err := stdcopy.StdCopy(stdout, stderr, att.Reader); err != nil && ctx.Err() == nil {
		return -1, fmt.Errorf("stream output: %w", err)
	}
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	ins, err := r.cli.ContainerExecInspect(ctx, ex.ID)
	if err != nil {
		return -1, fmt.Errorf("exec inspect: %w", err)
	}
	return ins.ExitCode, nil
}

func (r *dockerRun) run(ctx context.Context) (int, error) {
	j := r.job
	name := netName(j.ID)
	if _, err := r.cli.NetworkCreate(ctx, name, network.CreateOptions{Labels: labels(j)}); err != nil {
		return -1, fmt.Errorf("create network: %w", err)
	}
	r.netMade = true
	if _, err := r.cli.VolumeCreate(ctx, volume.CreateOptions{Name: name + "-src", Labels: labels(j)}); err != nil {
		return -1, fmt.Errorf("create volume: %w", err)
	}
	r.volMade = true

	for i, s := range allServices(j) {
		cfg, hc := serviceConfig(j, s)
		if err := r.start(ctx, fmt.Sprintf("%s-svc%d", name, i), s.Image, cfg, hc, []string{serviceAlias(s)}); err != nil {
			return -1, err
		}
	}
	jobCtr := name + "-job"
	cfg, hc := r.d.jobConfig(j, false)
	if err := r.start(ctx, jobCtr, j.Image, cfg, hc, nil); err != nil {
		return -1, err
	}

	if j.CloneURL != "" { // empty = no repo (tests, scratch jobs)
		if err := r.clone(ctx, jobCtr); err != nil {
			return -1, err
		}
	}
	r.restoreCache(ctx, jobCtr)
	for _, z := range j.DependencyArtifacts {
		pr, pw := io.Pipe()
		go func() { pw.CloseWithError(zipToTar(z, pw)) }()
		err := r.cli.CopyToContainer(ctx, jobCtr, workdir(j), pr, container.CopyToContainerOptions{})
		pr.CloseWithError(err)
		if err != nil {
			return -1, fmt.Errorf("extract dependency artifacts %s: %w", filepath.Base(z), err)
		}
	}

	env := jobEnv(j)
	code, err := r.exec(ctx, jobCtr, shellCmd(strings.Join(j.Script, "\n")), env, nil, r.log, r.log)
	if err != nil {
		return code, err
	}
	if len(j.AfterScript) > 0 { // always, in its own exec; its result never changes the job's
		if _, aerr := r.exec(ctx, jobCtr, shellCmd(strings.Join(j.AfterScript, "\n")), env, nil, r.log, r.log); aerr != nil && ctx.Err() == nil {
			fmt.Fprintf(r.log, "after_script failed: %v\n", aerr)
		}
	}
	if code == 0 {
		r.saveCache(ctx, jobCtr)
		r.collectArtifacts(ctx, jobCtr)
	}
	return code, nil
}

func (r *dockerRun) clone(ctx context.Context, jobCtr string) error {
	j := r.job
	env := []string{"CI_CLONE_URL=" + j.CloneURL, "CI_REF=" + j.Ref, "CI_COMMIT_SHA=" + j.SHA}
	ctr := jobCtr
	if code, err := r.exec(ctx, jobCtr, []string{"git", "--version"}, nil, nil, io.Discard, io.Discard); err != nil || code != 0 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ctr = netName(j.ID) + "-clone"
		cfg, hc := r.d.jobConfig(j, true)
		if err := r.start(ctx, ctr, r.d.cfg.HelperImage, cfg, hc, nil); err != nil {
			return err
		}
	}
	fmt.Fprintf(r.log, "Cloning %s (depth 20)\n", j.ProjectPath)
	code, err := r.exec(ctx, ctr, []string{"sh", "-e", "-c", cloneScript}, env, nil, r.log, r.log)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("clone failed (exit %d)", code)
	}
	return nil
}

func (r *dockerRun) restoreCache(ctx context.Context, ctr string) {
	j := r.job
	if r.d.cfg.CacheDir == "" || len(j.Cache.Paths) == 0 {
		return
	}
	f, err := os.Open(cacheFile(r.d.cfg.CacheDir, j))
	if err != nil {
		return // no cache yet
	}
	defer f.Close()
	if err := r.cli.CopyToContainer(ctx, ctr, workdir(j), f, container.CopyToContainerOptions{}); err != nil && ctx.Err() == nil {
		fmt.Fprintf(r.log, "cache restore failed: %v\n", err)
	}
}

// tarPaths streams tar of paths from the project dir into a temp file (needs tar in the image).
func (r *dockerRun) tarPaths(ctx context.Context, ctr string, paths []string, dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return nil, err
	}
	code, err := r.exec(ctx, ctr, tarCmd(paths), nil, nil, f, r.log)
	if err == nil && code != 0 {
		err = fmt.Errorf("tar exited %d", code)
	}
	if err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, err
	}
	return f, nil
}

func (r *dockerRun) saveCache(ctx context.Context, ctr string) {
	j := r.job
	if r.d.cfg.CacheDir == "" || len(j.Cache.Paths) == 0 {
		return
	}
	f, err := r.tarPaths(ctx, ctr, j.Cache.Paths, r.d.cfg.CacheDir)
	if err == nil {
		f.Close()
		err = os.Rename(f.Name(), cacheFile(r.d.cfg.CacheDir, j))
	}
	if err != nil && ctx.Err() == nil {
		fmt.Fprintf(r.log, "cache save failed: %v\n", err)
	}
}

func (r *dockerRun) collectArtifacts(ctx context.Context, ctr string) {
	j := r.job
	if r.d.cfg.ArtifactDir == "" || len(j.ArtifactPaths) == 0 {
		return
	}
	err := func() error {
		f, err := r.tarPaths(ctx, ctr, j.ArtifactPaths, r.d.cfg.ArtifactDir)
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		defer f.Close()
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		out, err := os.Create(filepath.Join(r.d.cfg.ArtifactDir, fmt.Sprintf("%d.zip", j.ID)))
		if err != nil {
			return err
		}
		if err := tarToZip(f, out); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	}()
	if err != nil && ctx.Err() == nil {
		fmt.Fprintf(r.log, "artifact upload failed: %v\n", err)
	}
}
