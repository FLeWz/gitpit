package githook

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"gitpit/internal/git"
	"gitpit/internal/mr"
	"gitpit/internal/repo"
	"gitpit/internal/settings"
)

// anonymous reports whether githttp marked this push as unauthenticated (only set when both switches were on).
func anonymous(env func(string) string) bool {
	return env("GITPIT_ANON") == "1" && env("GITPIT_USER_ID") == ""
}

// anonPreReceive lets an anonymous push touch refs/for/<existing branch> and nothing else:
// no branches, tags, deletes or refs/merge-requests/*.
func anonPreReceive(stdin io.Reader, stderr io.Writer) int {
	lines, _ := io.ReadAll(io.LimitReader(stdin, 1<<20))
	code := 0
	for _, l := range strings.Split(string(lines), "\n") {
		f := strings.Fields(l)
		if len(f) != 3 {
			continue
		}
		branch, ok := strings.CutPrefix(f[2], "refs/for/")
		switch {
		case !ok || branch == "":
			fmt.Fprintf(stderr, "gitpit: anonymous pushes may only go to refs/for/<branch> (rejected %s)\n", f[2])
		case strings.Trim(f[1], "0") == "":
			fmt.Fprintf(stderr, "gitpit: anonymous pushes cannot delete refs (%s)\n", f[2])
		case git.ValidRef(branch) != nil || exec.Command("git", "rev-parse", "--verify", "--quiet", "refs/heads/"+branch).Run() != nil:
			fmt.Fprintf(stderr, "gitpit: unknown target branch %q for anonymous merge request\n", branch)
		default:
			continue
		}
		code = 1
	}
	return code
}

// handleAnon is refsForHandler.handle for anonymous pushers. It re-checks both switches in the DB
// (githttp already did) so a hook run outside githttp cannot open the door.
func (h *refsForHandler) handleAnon(ctx context.Context, c refsForCommand, target string, repoID int64) string {
	set, err := settings.Get(ctx, h.pool)
	if err != nil {
		return h.fail(err)
	}
	rp, err := (&repo.Store{DB: h.pool}).GetByID(ctx, nil, repoID)
	if err != nil || !set.AllowAnonymousMRs || !rp.AnonymousMergeRequests || !rp.Public() || !rp.MergeRequestsEnabled || rp.Archived || rp.Importing() {
		return "anonymous merge requests are not enabled for this repository"
	}
	email, err := mr.ValidEmail(h.opts["email"])
	if err != nil {
		return h.fail(err)
	}
	dir := h.env("GIT_DIR")
	if dir == "" {
		dir = "."
	}
	g := git.Repo{Dir: dir}
	store := &mr.Store{DB: h.pool, Git: func(*repo.Repo) git.Repo { return g }}
	if _, err := g.ResolveRef(ctx, "refs/heads/"+target); err != nil {
		return "unknown target branch " + target
	}
	if _, err := g.ResolveRef(ctx, c.New); err != nil {
		return "pushed object is not a commit"
	}
	ip := h.env("GITPIT_CLIENT_IP")
	var m *mr.MR
	var token string
	verb := "created"
	if t := strings.TrimSpace(h.opts["token"]); t != "" {
		// A wrong or stale token is not an error: it just opens a new MR.
		if m, err = store.FindByToken(ctx, repoID, t); err != nil && !errors.Is(err, mr.ErrNotFound) && !errors.Is(err, mr.ErrForbidden) {
			return h.fail(err)
		}
	}
	if m != nil {
		if err = store.CheckBans(ctx, repoID, ip, m.AnonEmail); err == nil {
			err = store.UpdateHead(ctx, rp, m, c.New)
		}
		verb = "updated"
	} else {
		title, desc := strings.TrimSpace(h.opts["title"]), h.opts["description"]
		if title == "" {
			if cm, cerr := g.Commit(ctx, c.New); cerr == nil {
				title = cm.Subject()
			}
		}
		var cleanTitle, cleanDesc string
		if cleanTitle, cleanDesc, err = cleanText(title, desc); err == nil {
			m, token, err = store.OpenAnonymous(ctx, rp, ip, set, mr.NewMR{AnonName: mr.CleanAnonName(h.opts["name"]), AnonEmail: email,
				Title: cleanTitle, Description: cleanDesc, TargetBranch: target, HeadSHA: c.New})
		}
	}
	if err != nil {
		return h.fail(err)
	}
	base := strings.TrimRight(h.env("GITPIT_BASE_URL"), "/")
	if base == "" {
		base = "http://localhost:3000"
	}
	link := fmt.Sprintf("%s/%s/%s/merge_requests/%d/anon", base, rp.Owner, rp.Name, m.IID)
	fmt.Fprintf(h.stderr, "gitpit: merge request !%d %s: %s/%s/%s/merge_requests/%d\n", m.IID, verb, base, rp.Owner, rp.Name, m.IID)
	if m.State == "pending_review" {
		fmt.Fprintln(h.stderr, "gitpit: it is waiting for a maintainer to approve it before it becomes visible")
	}
	if verb == "created" { // an updating pusher already holds the token
		fmt.Fprintf(h.stderr, "gitpit: EDIT TOKEN (shown only once, keep it secret): %s\n", token)
		fmt.Fprintf(h.stderr, "gitpit: update with: git push ... HEAD:refs/for/%s -o email=%s -o token=<token>\n", target, email)
		fmt.Fprintf(h.stderr, "gitpit: comment on it at: %s?token=%s\n", link, token)
	}
	return ""
}
