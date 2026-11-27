package gitssh

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"gitpit/internal/auth"
	"gitpit/internal/db"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

func TestParseCommand(t *testing.T) {
	for in, want := range map[string]string{
		"git-upload-pack 'alice/r.git'":           "git-upload-pack alice r",
		"git-receive-pack '/alice/r.git'":         "git-receive-pack alice r",
		"git-upload-pack 'alice/r'":               "git-upload-pack alice r",
		"git-upload-pack '../x.git'":              "",
		"git-upload-pack 'a/../b.git'":            "",
		"git-upload-pack 'a/b/c.git'":             "",
		"git-upload-pack 'a/b.git'; id":           "",
		"git-upload-pack alice/r.git":             "",
		"git-upload-pack 'a/b.git' --foo":         "",
		"git-upload-pack '$(id)/b.git'":           "",
		"git-lfs-authenticate 'a/b.git' download": "",
		"ls": "",
		"":   "",
	} {
		v, o, n, ok := ParseCommand(in)
		got := ""
		if ok {
			got = v + " " + o + " " + n
		}
		if got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestParseSSHKey(t *testing.T) {
	ed, _, _ := ed25519.GenerateKey(rand.Reader)
	edPub, _ := ssh.NewPublicKey(ed)
	ok := string(ssh.MarshalAuthorizedKey(edPub))
	weak, _ := rsa.GenerateKey(rand.Reader, 1024)
	weakPub, _ := ssh.NewPublicKey(&weak.PublicKey)
	for name, c := range map[string]struct {
		in  string
		bad bool
	}{
		"ed25519":      {ok, false},
		"with comment": {strings.TrimSpace(ok) + " me@host", false},
		"weak rsa":     {string(ssh.MarshalAuthorizedKey(weakPub)), true},
		"garbage":      {"ssh-ed25519 nope", true},
		"options":      {`command="id" ` + ok, true},
		"empty":        {"", true},
		"two lines":    {ok + ok, true},
	} {
		_, fp, kt, err := auth.ParseSSHKey(c.in)
		if (err != nil) != c.bad || (err == nil && (!strings.HasPrefix(fp, "SHA256:") || kt != "ssh-ed25519")) {
			t.Errorf("%s: err=%v fp=%q kt=%q", name, err, fp, kt)
		}
	}
}

func TestEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := db.TestPool(t)
	store := &repo.Store{DB: pool, Root: t.TempDir()}
	mk := func(name string) (*user.User, string) {
		u, err := user.Create(ctx, pool, name, "", "user", "h")
		if err != nil {
			t.Fatal(err)
		}
		_, priv, _ := ed25519.GenerateKey(rand.Reader)
		sg, _ := ssh.NewSignerFromKey(priv)
		if err := auth.AddSSHKey(ctx, pool, u.ID, "k", string(ssh.MarshalAuthorizedKey(sg.PublicKey()))); err != nil {
			t.Fatal(err)
		}
		blk, _ := ssh.MarshalPrivateKey(priv, "")
		f := filepath.Join(t.TempDir(), "id")
		os.WriteFile(f, pem.EncodeToMemory(blk), 0o600)
		return u, f
	}
	alice, aliceKey := mk("alice")
	bob, bobKey := mk("bob")
	_, strangerKey := func() (int, string) {
		_, priv, _ := ed25519.GenerateKey(rand.Reader)
		blk, _ := ssh.MarshalPrivateKey(priv, "")
		f := filepath.Join(t.TempDir(), "id")
		os.WriteFile(f, pem.EncodeToMemory(blk), 0o600)
		return 0, f
	}()
	for _, n := range []string{"priv", "shared"} {
		if _, err := store.Create(ctx, alice, n, repo.CreateOpts{Visibility: "private"}); err != nil {
			t.Fatal(err)
		}
	}
	shared, _ := store.Get(ctx, alice, "alice", "shared")
	if err := store.SetCollaborator(ctx, shared, "bob", "read"); err != nil {
		t.Fatal(err)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- (&Server{Store: store}).Serve(ctx, l) }()
	host, port, _ := net.SplitHostPort(l.Addr().String())

	git := func(dir, key string, args ...string) (string, error) {
		c := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@x.test", "-c", "init.defaultBranch=main"}, args...)...)
		c.Dir = dir
		c.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_SSH_COMMAND=ssh -i "+key+" -p "+port+" -o IdentitiesOnly=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o BatchMode=yes -o LogLevel=ERROR")
		out, err := c.CombinedOutput()
		return string(out), err
	}
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("no ssh client")
	}
	url := func(r string) string { return "ssh://git@" + host + "/alice/" + r + ".git" }
	work := t.TempDir()
	must := func(out string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	mustFail := func(what, out string, err error) string {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected failure\n%s", what, out)
		}
		return out
	}

	a := filepath.Join(work, "a")
	must(git(work, aliceKey, "clone", url("priv"), a))
	os.WriteFile(filepath.Join(a, "f"), []byte("hi\n"), 0o644)
	must(git(a, aliceKey, "add", "."))
	must(git(a, aliceKey, "commit", "-m", "one"))
	must(git(a, aliceKey, "push", "origin", "HEAD:refs/heads/main"))
	b := filepath.Join(work, "b")
	must(git(work, aliceKey, "clone", url("priv"), b))
	if got, _ := os.ReadFile(filepath.Join(b, "f")); string(got) != "hi\n" {
		t.Fatalf("clone content %q", got)
	}
	if fi, err := os.Stat(filepath.Join(store.Root, "ssh", "host_ed25519")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("host key: %v %v", fi, err)
	}
	keys, _ := auth.ListSSHKeys(ctx, pool, alice.ID)
	if keys[0].LastUsed == nil {
		t.Error("last_used_at not set")
	}

	out, err := git(work, strangerKey, "clone", url("priv"), filepath.Join(work, "x1"))
	mustFail("unknown key", out, err)
	out, err = git(work, bobKey, "clone", url("priv"), filepath.Join(work, "x2"))
	if !strings.Contains(mustFail("other's private repo", out, err), notFound) {
		t.Errorf("want %q, got %s", notFound, out)
	}
	out, err = git(work, bobKey, "clone", "ssh://git@"+host+"/alice/missing.git", filepath.Join(work, "x3"))
	if !strings.Contains(mustFail("missing", out, err), notFound) {
		t.Errorf("want %q, got %s", notFound, out)
	}

	// read-only collaborator: can clone, cannot push
	must(git(a, aliceKey, "push", url("shared"), "HEAD:refs/heads/main"))
	c := filepath.Join(work, "c")
	must(git(work, bobKey, "clone", url("shared"), c))
	os.WriteFile(filepath.Join(c, "g"), []byte("x"), 0o644)
	must(git(c, bobKey, "add", "."))
	must(git(c, bobKey, "commit", "-m", "two"))
	out, err = git(c, bobKey, "push", "origin", "HEAD:refs/heads/main")
	if !strings.Contains(mustFail("ro push", out, err), "write access") {
		t.Errorf("unexpected: %s", out)
	}

	// disabled user is rejected at auth
	if err := user.SetDisabled(ctx, pool, bob.ID, true); err != nil {
		t.Fatal(err)
	}
	out, err = git(work, bobKey, "clone", url("shared"), filepath.Join(work, "x4"))
	mustFail("disabled user", out, err)

	// forbidden commands via the Go client: no shell, no other commands, no pty
	cfg := &ssh.ClientConfig{User: "git", HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second}
	raw, _ := os.ReadFile(aliceKey)
	sg, _ := ssh.ParsePrivateKey(raw)
	cfg.Auth = []ssh.AuthMethod{ssh.PublicKeys(sg)}
	cl, err := ssh.Dial("tcp", l.Addr().String(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	for _, cmd := range []string{"ls", "git-upload-pack '/etc'", "git-upload-pack 'alice/priv.git'; id", "git-upload-pack '../alice/priv.git'", "git-lfs-authenticate 'alice/priv.git' download"} {
		s, _ := cl.NewSession()
		o, err := s.CombinedOutput(cmd)
		if err == nil {
			t.Errorf("%q should fail, got %q", cmd, o)
		}
		s.Close()
	}
	s, _ := cl.NewSession()
	if err := s.Shell(); err == nil {
		if err := s.Wait(); err == nil {
			t.Error("interactive shell must fail")
		}
	}
	s2, _ := cl.NewSession()
	if err := s2.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err == nil {
		t.Error("pty must be refused")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("server did not stop")
	}
}
