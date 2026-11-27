package runner

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

type VMConfig struct {
	ImagesDir string // <name>.qcow2 base images, default /data/vm/images
	WorkDir   string // per-job overlays/seed; default os.TempDir()
	AllowTCG  bool   // admin `vm_allow_tcg`: run without KVM (slow)
}

// VM runs jobs in a throwaway QEMU VM. The base image must have cloud-init, bash and git.
// shortcut: no cache/artifact support in VMs yet; add via scp when a VM job needs them.
type VM struct {
	cfg     VMConfig
	kvmPath string                                                       // injectable for tests
	runCmd  func(ctx context.Context, name string, args ...string) error // injectable for tests
	sshWait time.Duration
}

func NewVM(cfg VMConfig) *VM {
	if cfg.ImagesDir == "" {
		cfg.ImagesDir = "/data/vm/images"
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = os.TempDir()
	}
	return &VM{cfg: cfg, kvmPath: "/dev/kvm", sshWait: 120 * time.Second, runCmd: func(ctx context.Context, name string, args ...string) error {
		out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s: %w: %s", name, err, bytes.TrimSpace(out))
		}
		return nil
	}}
}

func (v *VM) Name() string { return "vm" }

func (v *VM) Available(ctx context.Context) error {
	if !v.cfg.AllowTCG {
		f, err := os.OpenFile(v.kvmPath, os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("vm executor needs %s (KVM; set vm_allow_tcg to emulate, very slow): %w", v.kvmPath, err)
		}
		f.Close()
	}
	for _, b := range []string{"qemu-system-x86_64", "qemu-img"} {
		if _, err := exec.LookPath(b); err != nil {
			return fmt.Errorf("vm executor: %s not found in PATH", b)
		}
	}
	if _, _, err := isoTool(); err != nil {
		return err
	}
	return nil
}

// ---- pure builders (unit-tested) ----

var imageName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

func qemuArgs(overlay, seed string, port, memMB, cpus int, tcg bool) []string {
	a := []string{"-m", strconv.Itoa(memMB), "-smp", strconv.Itoa(cpus), "-nographic",
		"-drive", "file=" + overlay + ",if=virtio,format=qcow2",
		"-drive", "file=" + seed + ",if=virtio,format=raw,readonly=on",
		"-netdev", fmt.Sprintf("user,id=n0,hostfwd=tcp:127.0.0.1:%d-:22", port),
		"-device", "virtio-net-pci,netdev=n0"}
	if tcg {
		return append(a, "-accel", "tcg")
	}
	return append(a, "-enable-kvm")
}

func overlayArgs(base, overlay string) []string {
	return []string{"create", "-f", "qcow2", "-b", base, "-F", "qcow2", overlay}
}

func userData(pubKey string) string {
	return "#cloud-config\nssh_pwauth: false\nusers:\n  - name: gitpit\n    shell: /bin/bash\n    sudo: ALL=(ALL) NOPASSWD:ALL\n    ssh_authorized_keys:\n      - " + strings.TrimSpace(pubKey) + "\n"
}

func metaData(id int64) string {
	return fmt.Sprintf("instance-id: gitpit-job-%d\nlocal-hostname: gitpit-job-%d\n", id, id)
}

// isoTool returns the first available ISO builder and a function building its args.
func isoTool() (string, func(out, dir string) []string, error) {
	for _, t := range []string{"genisoimage", "mkisofs", "xorriso"} {
		p, err := exec.LookPath(t)
		if err != nil {
			continue
		}
		if t == "xorriso" {
			return p, func(out, dir string) []string {
				return []string{"-as", "mkisofs", "-o", out, "-V", "cidata", "-J", "-r", dir}
			}, nil
		}
		return p, func(out, dir string) []string {
			return []string{"-output", out, "-volid", "cidata", "-joliet", "-rock", dir}
		}, nil
	}
	return "", nil, errors.New("vm executor: need genisoimage, mkisofs or xorriso to build the cloud-init seed ISO")
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// vmScript builds the shell script: env, clone, cd, then the job lines.
func vmScript(j *Job, lines []string, clone bool) (string, error) {
	var b strings.Builder
	b.WriteString("set -e\n")
	env := map[string]string{"CI": "true", "CI_JOB_ID": fmt.Sprint(j.ID), "CI_COMMIT_SHA": j.SHA, "CI_REF": j.Ref, "CI_PROJECT_PATH": j.ProjectPath, "CI_PROJECT_DIR": workdir(j)}
	for k, val := range j.Variables {
		env[k] = val
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		if !envName.MatchString(k) {
			return "", fmt.Errorf("invalid variable name %q", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "export %s=%s\n", k, shellQuote(env[k]))
	}
	fmt.Fprintf(&b, "sudo mkdir -p %s && sudo chown \"$(id -u):$(id -g)\" %s\n", shellQuote(workdir(j)), shellQuote(workdir(j)))
	fmt.Fprintf(&b, "cd %s\n", shellQuote(workdir(j)))
	if clone {
		b.WriteString("export CI_CLONE_URL=" + shellQuote(j.CloneURL) + "\n" + cloneScript + "\n")
	}
	b.WriteString(strings.Join(lines, "\n") + "\n")
	return b.String(), nil
}

// ---- run ----

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func (v *VM) Run(ctx context.Context, job *Job, log io.Writer) (code int, err error) {
	if !imageName.MatchString(job.Image) {
		return -1, fmt.Errorf("invalid vm image name %q", job.Image)
	}
	base := filepath.Join(v.cfg.ImagesDir, job.Image+".qcow2")
	if _, err := os.Stat(base); err != nil {
		return -1, fmt.Errorf("vm base image: %w", err)
	}
	isoPath, isoArgs, err := isoTool()
	if err != nil {
		return -1, err
	}
	secrets := append([]string{}, job.SecretValues...)
	if i := strings.Index(job.CloneURL, "@"); i > 0 { // token lives in userinfo
		if j := strings.Index(job.CloneURL, "://"); j >= 0 && j+3 < i {
			secrets = append(secrets, strings.Split(job.CloneURL[j+3:i], ":")...)
		}
	}
	mw := NewMaskWriter(log, secrets)
	defer mw.Flush()
	if job.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, job.Timeout)
		defer cancel()
	}

	dir, err := os.MkdirTemp(v.cfg.WorkDir, fmt.Sprintf("gitpit-job-%d-", job.ID))
	if err != nil {
		return -1, err
	}
	defer os.RemoveAll(dir) // overlay, seed, key

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return -1, err
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return -1, err
	}
	seedDir := filepath.Join(dir, "seed")
	if err := os.Mkdir(seedDir, 0o700); err != nil {
		return -1, err
	}
	if err := os.WriteFile(filepath.Join(seedDir, "user-data"), []byte(userData(string(ssh.MarshalAuthorizedKey(sshPub)))), 0o600); err != nil {
		return -1, err
	}
	if err := os.WriteFile(filepath.Join(seedDir, "meta-data"), []byte(metaData(job.ID)), 0o600); err != nil {
		return -1, err
	}
	seed, overlay := filepath.Join(dir, "seed.iso"), filepath.Join(dir, "overlay.qcow2")
	if err := v.runCmd(ctx, isoPath, isoArgs(seed, seedDir)...); err != nil {
		return -1, fmt.Errorf("build seed iso: %w", err)
	}
	if err := v.runCmd(ctx, "qemu-img", overlayArgs(base, overlay)...); err != nil {
		return -1, fmt.Errorf("create overlay: %w", err)
	}
	port, err := freePort()
	if err != nil {
		return -1, err
	}
	memMB, cpus := int(job.MemoryBytes>>20), int(job.CPUs)
	if memMB == 0 {
		memMB = 2048
	}
	if cpus == 0 {
		cpus = 2
	}
	// not CommandContext: we kill explicitly in the defer so poweroff gets a chance first
	qemu := exec.Command("qemu-system-x86_64", qemuArgs(overlay, seed, port, memMB, cpus, v.cfg.AllowTCG)...)
	if err := qemu.Start(); err != nil {
		return -1, fmt.Errorf("start qemu: %w", err)
	}
	var cli *ssh.Client
	defer func() {
		if cli != nil {
			if s, e := cli.NewSession(); e == nil {
				_ = s.Run("sudo poweroff")
				s.Close()
			}
			cli.Close()
		}
		_ = qemu.Process.Kill()
		_, _ = qemu.Process.Wait()
	}()

	cli, err = v.waitSSH(ctx, port, signer)
	if err != nil {
		return -1, err
	}
	main, err := vmScript(job, job.Script, true)
	if err != nil {
		return -1, err
	}
	code, err = runSSH(ctx, cli, main, mw)
	if err == nil && len(job.AfterScript) > 0 {
		if as, aerr := vmScript(job, job.AfterScript, false); aerr == nil {
			if _, aerr = runSSH(ctx, cli, as, mw); aerr != nil && ctx.Err() == nil {
				fmt.Fprintf(mw, "after_script failed: %v\n", aerr)
			}
		}
	}
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return -1, fmt.Errorf("job timed out after %s", job.Timeout)
		}
		return -1, ctx.Err()
	}
	return code, err
}

func (v *VM) waitSSH(ctx context.Context, port int, signer ssh.Signer) (*ssh.Client, error) {
	conf := &ssh.ClientConfig{
		User: "gitpit", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), // fresh VM on a loopback-only forward
		Timeout:         5 * time.Second,
	}
	deadline := time.Now().Add(v.sshWait)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	var last error
	for time.Now().Before(deadline) {
		c, err := ssh.Dial("tcp", addr, conf)
		if err == nil {
			return c, nil
		}
		last = err
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return nil, fmt.Errorf("vm ssh not up after %s: %w", v.sshWait, last)
}

func runSSH(ctx context.Context, cli *ssh.Client, script string, out io.Writer) (int, error) {
	s, err := cli.NewSession()
	if err != nil {
		return -1, err
	}
	defer s.Close()
	s.Stdout, s.Stderr = out, out
	s.Stdin = strings.NewReader(script)
	done := make(chan error, 1)
	go func() { done <- s.Run("bash -s") }()
	select {
	case <-ctx.Done():
		return -1, ctx.Err() // deferred qemu kill ends the remote process
	case err := <-done:
		var ee *ssh.ExitError
		switch {
		case err == nil:
			return 0, nil
		case errors.As(err, &ee):
			return ee.ExitStatus(), nil
		}
		return -1, err
	}
}
