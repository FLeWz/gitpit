package githook

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"gitpit/internal/git"
	"gitpit/internal/mr"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

// ---- pkt-line (git's proc-receive protocol, version 1)

// readPkt returns the next packet payload without trailing newline; flush is true for "0000".
func readPkt(r *bufio.Reader) (data string, flush bool, err error) {
	var hdr [4]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return
	}
	n, perr := strconv.ParseUint(string(hdr[:]), 16, 16)
	if perr != nil || (n > 0 && n < 4) {
		return "", false, fmt.Errorf("bad pkt-line header %q", hdr[:])
	}
	if n == 0 {
		return "", true, nil
	}
	buf := make([]byte, n-4)
	if _, err = io.ReadFull(r, buf); err != nil {
		return
	}
	return strings.TrimSuffix(string(buf), "\n"), false, nil
}

func writePkt(w io.Writer, s string) { fmt.Fprintf(w, "%04x%s", len(s)+4, s) }

// readSection reads packets up to the next flush.
func readSection(r *bufio.Reader) ([]string, error) {
	var out []string
	for {
		d, flush, err := readPkt(r)
		if err != nil || flush {
			return out, err
		}
		out = append(out, d)
	}
}

// ---- authorization

// authorizeRefsFor decides whether the pusher described by the hook env may open or update merge requests
// through refs/for/*. It is the one place milestone 10b extends to let anonymous pushers in under the
// instance + repo switches (env GITPIT_USER_ID is empty for them).
func authorizeRefsFor(env func(string) string) (allowed bool, reason string) {
	if _, err := strconv.ParseInt(env("GITPIT_USER_ID"), 10, 64); err != nil && !anonymous(env) {
		return false, "anonymous merge requests are not enabled; authenticate with a personal access token or SSH key"
	}
	return true, ""
}

// ---- proc-receive

// refsForCommand is one `old new ref` line.
type refsForCommand struct{ Old, New, Ref string }

// procReceive implements `gitpit hook proc-receive`: for each refs/for/<branch> command it opens a merge
// request, or updates the one with the same topic (same author), and reports ok/ng per ref. Nothing is
// written under refs/heads/*. Messages for the pusher go to stderr (git relays hook stderr as "remote:").
func procReceive(env func(string) string, stdin io.Reader, stdout, stderr io.Writer) int {
	in := bufio.NewReader(stdin)
	hdr, err := readSection(in)
	if err != nil || len(hdr) == 0 || !strings.HasPrefix(hdr[0], "version=1") {
		fmt.Fprintln(stderr, "gitpit: proc-receive: cannot negotiate protocol version")
		return 1
	}
	// Features follow a NUL; push options are only sent when we echo "push-options" back.
	_, feats, _ := strings.Cut(hdr[0], "\x00")
	wantOpts := strings.Contains(" "+feats+" ", " push-options ")
	if wantOpts {
		writePkt(stdout, "version=1\x00push-options")
	} else {
		writePkt(stdout, "version=1")
	}
	io.WriteString(stdout, "0000")
	lines, err := readSection(in)
	if err != nil {
		fmt.Fprintln(stderr, "gitpit: proc-receive: read commands:", err)
		return 1
	}
	var cmds []refsForCommand
	for _, l := range lines {
		if f := strings.Fields(l); len(f) == 3 {
			cmds = append(cmds, refsForCommand{f[0], f[1], f[2]})
		}
	}
	opts := map[string]string{}
	var optLines []string
	if wantOpts {
		if optLines, err = readSection(in); err != nil {
			fmt.Fprintln(stderr, "gitpit: proc-receive: read push options:", err)
			return 1
		}
	}
	for _, o := range optLines {
		k, v, _ := strings.Cut(o, "=")
		opts[k] = v
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h := &refsForHandler{env: env, opts: opts, stderr: stderr}
	defer func() {
		if h.pool != nil {
			h.pool.Close()
		}
	}()
	for _, c := range cmds {
		if msg := h.handle(ctx, c); msg != "" {
			writePkt(stdout, "ng "+c.Ref+" "+msg)
		} else {
			writePkt(stdout, "ok "+c.Ref)
		}
	}
	io.WriteString(stdout, "0000")
	return 0
}

type refsForHandler struct {
	env    func(string) string
	opts   map[string]string
	stderr io.Writer

	pool *pgxpool.Pool
}

// handle processes one command; a non-empty return is the rejection reason.
func (h *refsForHandler) handle(ctx context.Context, c refsForCommand) string {
	if ok, why := authorizeRefsFor(h.env); !ok {
		return why
	}
	target := strings.TrimPrefix(c.Ref, "refs/for/")
	if target == "" || target == c.Ref || git.ValidRef(target) != nil || !shaRe.MatchString(c.New) || strings.Trim(c.New, "0") == "" {
		return "invalid ref: push to refs/for/<target-branch>"
	}
	repoID, _ := strconv.ParseInt(h.env("GITPIT_REPO_ID"), 10, 64)
	uid, _ := strconv.ParseInt(h.env("GITPIT_USER_ID"), 10, 64)
	if repoID == 0 || h.env("GITPIT_DATABASE_URL") == "" {
		return "not pushed through gitpit: merge requests are unavailable"
	}
	if h.pool == nil {
		pool, err := pgxpool.New(ctx, h.env("GITPIT_DATABASE_URL"))
		if err != nil {
			fmt.Fprintln(h.stderr, "gitpit: proc-receive:", err)
			return "internal error"
		}
		h.pool = pool
	}
	if uid == 0 { // authorizeRefsFor let an anonymous pusher through
		return h.handleAnon(ctx, c, target, repoID)
	}
	u, err := user.ByID(ctx, h.pool, uid)
	if err != nil || u.Disabled {
		return "unknown or disabled user"
	}
	rp, err := (&repo.Store{DB: h.pool}).GetByID(ctx, u, repoID)
	if err != nil || !repo.Can(u, rp, repo.Write) {
		return "you do not have write access to this repository"
	}
	if !rp.MergeRequestsEnabled {
		return "merge requests are disabled for this repository"
	}
	dir := h.env("GIT_DIR")
	if dir == "" {
		dir = "."
	}
	store := &mr.Store{DB: h.pool, Git: func(*repo.Repo) git.Repo { return git.Repo{Dir: dir} }}
	g := git.Repo{Dir: dir}
	if _, err := g.ResolveRef(ctx, "refs/heads/"+target); err != nil {
		return "unknown target branch " + target
	}
	if _, err := g.ResolveRef(ctx, c.New); err != nil {
		return "pushed object is not a commit"
	}
	topic := strings.TrimSpace(h.opts["topic"])
	title, desc := strings.TrimSpace(h.opts["title"]), h.opts["description"]

	var m *mr.MR
	if topic != "" {
		if m, err = store.FindOpenByTopic(ctx, rp.ID, u.ID, target, topic); err != nil && !errors.Is(err, mr.ErrNotFound) {
			return h.fail(err)
		}
	}
	verb := "created"
	if m != nil {
		err = store.UpdateHead(ctx, rp, m, c.New)
		verb = "updated"
	} else {
		if title == "" {
			if cm, cerr := g.Commit(ctx, c.New); cerr == nil {
				title = cm.Subject()
			}
		}
		var cleanTitle, cleanDesc string
		if cleanTitle, cleanDesc, err = cleanText(title, desc); err == nil {
			m, err = store.Open(ctx, rp, mr.NewMR{Source: "push", AuthorID: u.ID, Title: cleanTitle, Description: cleanDesc,
				TargetBranch: target, Topic: topic, HeadSHA: c.New})
		}
	}
	if err != nil {
		return h.fail(err)
	}
	base := strings.TrimRight(h.env("GITPIT_BASE_URL"), "/")
	if base == "" {
		base = "http://localhost:3000"
	}
	fmt.Fprintf(h.stderr, "gitpit: merge request !%d %s: %s/%s/%s/merge_requests/%d\n", m.IID, verb, base, rp.Owner, rp.Name, m.IID)
	return ""
}

// cleanText applies the same title/description rules as the web form.
func cleanText(title, desc string) (string, string, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return "", "", user.InvalidError("title is required (-o title=...)")
	}
	if len(title) > 256 || len(desc) > 65536 {
		return "", "", user.InvalidError("title or description is too long")
	}
	return title, desc, nil
}

// fail turns an error into a rejection reason; input errors are shown, anything else is logged.
func (h *refsForHandler) fail(err error) string {
	var ie user.InvalidError
	if errors.As(err, &ie) {
		return ie.Error()
	}
	fmt.Fprintln(h.stderr, "gitpit: proc-receive:", err)
	return "internal error"
}
