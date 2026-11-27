package repo

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gitpit/internal/git"
	"gitpit/internal/user"
)

// allowedSchemes is the set of clone transports; file://, ssh and ext:: are never allowed.
// Tests widen it (and GIT_ALLOW_PROTOCOL follows it).
var allowedSchemes = map[string]bool{"http": true, "https": true, "git": true}

var (
	importTimeout = 30 * time.Minute
	importWorkers = 2
	importQueue   = make(chan importJob, 64)
	importOnce    sync.Once
	importHook    func() // test seam: runs in the worker after the repo is marked running
)

// resolveHost is a test seam (no DNS in tests).
var resolveHost = func(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

func blockedAddr(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	return !a.IsValid() || a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsMulticast() ||
		a.IsUnspecified() || cgnat.Contains(a)
}

// importTarget resolves the URL's host once, rejects it if ANY address is internal (unless allowPrivate),
// and returns the URL to clone plus git -c options that pin the validated addresses and refuse redirects.
// Hostless schemes (file, tests only) pass through. shortcut: proxies from the environment resolve DNS
// themselves, so an http(s)_proxy on the server bypasses the pin; do not set one for the gitpit process.
func importTarget(ctx context.Context, raw string, allowPrivate bool) (string, []string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return raw, nil, nil
	}
	host := u.Hostname()
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if !allowPrivate && port != "" && port != "80" && port != "443" && port != "9418" {
		return "", nil, user.InvalidError("only ports 80, 443 and 9418 can be imported from")
	}
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{a}
	} else {
		// curl/git read 2130706433, 0x7f.1, 0177.0.0.1 as IPs; never hand such a name to them
		last := host[strings.LastIndex(host, ".")+1:]
		if last == "" || strings.Trim(last, "0123456789") == "" || strings.HasPrefix(strings.ToLower(last), "0x") {
			return "", nil, user.InvalidError("that host is not allowed")
		}
		if addrs, err = resolveHost(ctx, host); err != nil || len(addrs) == 0 {
			return "", nil, user.InvalidError("could not resolve the host")
		}
	}
	ips := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if !allowPrivate && blockedAddr(a) {
			return "", nil, user.InvalidError("that host is not allowed (internal address)")
		}
		ips = append(ips, a.Unmap().WithZone("").String())
	}
	opts := []string{"-c", "http.followRedirects=false"}
	if scheme == "git" {
		// git:// cannot pin a name: connect to the validated literal instead (virtual-host daemons won't work)
		ip := ips[0]
		if strings.Contains(ip, ":") {
			ip = "[" + ip + "]"
		}
		if port != "" {
			ip += ":" + port
		}
		u.Host = ip
		return u.String(), opts, nil
	}
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[scheme]
	}
	return raw, append(opts, "-c", "http.curloptResolve="+host+":"+port+":"+strings.Join(ips, ",")), nil
}

type ImportOpts struct {
	URL, Username, Token string // Username/Token optional, http(s) only; never stored or logged
	Description          string
	Visibility           string
}

type importJob struct {
	s        *Store
	r        *Repo
	url      string
	user, tk string
}

// ParseImportURL validates a clone URL. Errors never echo the input.
func ParseImportURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 || strings.ContainsAny(raw, " \t\r\n\x00") || strings.HasPrefix(raw, "-") {
		return "", user.InvalidError("enter a valid repository URL")
	}
	u, err := url.Parse(raw)
	if err != nil || !allowedSchemes[strings.ToLower(u.Scheme)] {
		return "", user.InvalidError("only http://, https:// and git:// URLs can be imported")
	}
	if u.Host == "" && u.Scheme != "file" {
		return "", user.InvalidError("the URL has no host")
	}
	if u.User != nil {
		return "", user.InvalidError("do not put credentials in the URL; use the username and token fields")
	}
	return u.String(), nil
}

// StartImport creates the repo row (import_status=pending) and queues the clone.
func (s *Store) StartImport(ctx context.Context, owner *user.User, name string, o ImportOpts) (*Repo, error) {
	if err := ValidName(name); err != nil {
		return nil, err
	}
	u, err := ParseImportURL(o.URL)
	if err != nil {
		return nil, err
	}
	if o.Token != "" && !strings.HasPrefix(u, "http") {
		return nil, user.InvalidError("credentials work with http(s) URLs only")
	}
	if o.Visibility == "" {
		o.Visibility = "private"
	}
	if err := validVisibility(o.Visibility); err != nil {
		return nil, err
	}
	if err := checkDescription(o.Description); err != nil {
		return nil, err
	}
	var id int64
	err = s.DB.QueryRow(ctx, `INSERT INTO repos (owner_id, name, description, visibility, import_status)
		VALUES ($1,$2,$3,$4,'pending') RETURNING id`, owner.ID, name, o.Description, o.Visibility).Scan(&id)
	if isUnique(err) {
		return nil, ErrExists
	}
	if err != nil {
		return nil, fmt.Errorf("create repo %s/%s: %w", owner.Username, name, err)
	}
	r, err := s.Get(ctx, owner, owner.Username, name)
	if err != nil {
		return nil, err
	}
	importOnce.Do(func() {
		for range importWorkers {
			go func() {
				for j := range importQueue {
					j.run()
				}
			}()
		}
	})
	select {
	case importQueue <- importJob{s, r, u, o.Username, o.Token}:
		return r, nil
	default:
		s.DB.Exec(context.WithoutCancel(ctx), `DELETE FROM repos WHERE id=$1`, id)
		return nil, user.InvalidError("too many imports are queued, try again later")
	}
}

// RecoverImports marks imports interrupted by a restart as failed (the queue is in memory).
func (s *Store) RecoverImports(ctx context.Context) error {
	_, err := s.DB.Exec(ctx, `UPDATE repos SET import_status='failed', import_error='interrupted by a server restart'
		WHERE import_status IN ('pending','running')`)
	return err
}

func (j importJob) run() {
	ctx, cancel := context.WithTimeout(context.Background(), importTimeout)
	defer cancel()
	s, r := j.s, j.r
	if _, err := s.DB.Exec(ctx, `UPDATE repos SET import_status='running' WHERE id=$1 AND import_status='pending'`, r.ID); err != nil {
		slog.Error("import: mark running", "repo", r.ID, "err", err)
		return
	}
	if importHook != nil {
		importHook()
	}
	branch, err := j.clone(ctx)
	if err != nil {
		os.RemoveAll(s.Dir(r))
		msg := j.redact(err.Error())
		if len(msg) > 500 {
			msg = msg[:500]
		}
		slog.Warn("import failed", "repo", r.Owner+"/"+r.Name, "err", msg)
		s.DB.Exec(context.WithoutCancel(ctx), `UPDATE repos SET import_status='failed', import_error=$2 WHERE id=$1`, r.ID, msg)
		return
	}
	if _, err := s.DB.Exec(context.WithoutCancel(ctx), `UPDATE repos SET import_status='done', import_error='',
		default_branch=COALESCE(NULLIF($2,''), default_branch), updated_at=now() WHERE id=$1`, r.ID, branch); err != nil {
		slog.Error("import: mark done", "repo", r.ID, "err", err)
	}
}

// redact removes the credentials from text that may come from git's stderr.
func (j importJob) redact(s string) string {
	for _, secret := range []string{j.tk, j.user, basicAuth(j.user, j.tk)} {
		if len(secret) > 0 {
			s = strings.ReplaceAll(s, secret, "***")
		}
	}
	return s
}

func basicAuth(user, token string) string {
	if token == "" {
		return ""
	}
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + token))
}

// clone mirrors the remote into the repo dir and returns the remote's default branch ("" if empty).
// Credentials travel only in the child's environment (http.extraHeader), so they are neither in argv nor
// in the repo's config.
func (j importJob) clone(ctx context.Context) (string, error) {
	dir := j.s.Dir(j.r)
	os.RemoveAll(dir)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return "", err
	}
	protos := make([]string, 0, len(allowedSchemes))
	for k := range allowedSchemes {
		protos = append(protos, k)
	}
	env := append(os.Environ(), "GIT_ALLOW_PROTOCOL="+strings.Join(protos, ":"), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true")
	if j.tk != "" {
		env = append(env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader",
			"GIT_CONFIG_VALUE_0=Authorization: Basic "+basicAuth(j.user, j.tk))
	}
	cloneURL, pin, err := importTarget(ctx, j.url, j.s.ImportAllowPrivate)
	if err != nil {
		return "", err
	}
	var errb bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", append(pin, "clone", "--mirror", "--quiet", "--", cloneURL, dir)...)
	cmd.Env, cmd.Stderr = env, &errb
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("clone timed out or was canceled")
		}
		return "", fmt.Errorf("git clone failed: %s", strings.TrimSpace(errb.String()))
	}
	// a mirror config would let `git fetch` overwrite local refs and keeps the remote URL around
	gitRun(ctx, dir, nil, nil, "config", "--remove-section", "remote.origin")
	if err := installHooks(ctx, dir); err != nil {
		return "", err
	}
	b, err := gitRun(ctx, dir, nil, nil, "symbolic-ref", "--short", "-q", "HEAD")
	if err != nil || git.ValidRef(b) != nil {
		return "", nil
	}
	return b, nil
}
