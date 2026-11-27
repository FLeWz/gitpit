package githook

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"gitpit/internal/repo"
)

// checkProtection enforces protected-branch rules on the pre-receive lines (returns the exit code).
// MR merges by the server never come through here (update-ref in-process). Fails closed if the DB is unreachable.
func checkProtection(env func(string) string, lines string, stderr io.Writer) int {
	id, err := strconv.ParseInt(env("GITPIT_REPO_ID"), 10, 64)
	if err != nil || env("GITPIT_DATABASE_URL") == "" {
		return 0 // not pushed through gitpit
	}
	var refs [][]string
	for _, l := range strings.Split(lines, "\n") {
		if f := strings.Fields(l); len(f) == 3 && strings.HasPrefix(f[2], "refs/heads/") {
			refs = append(refs, f)
		}
	}
	if len(refs) == 0 {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, env("GITPIT_DATABASE_URL"))
	var rules []repo.Protection
	if err == nil {
		defer conn.Close(ctx)
		rules, err = repo.ListProtections(ctx, conn, id)
	}
	if err != nil {
		fmt.Fprintln(stderr, "gitpit: cannot check branch protection:", err)
		return 1
	}
	code := 0
	for _, f := range refs {
		old, new, branch := f[0], f[1], strings.TrimPrefix(f[2], "refs/heads/")
		var p repo.Protection
		hit := false
		for _, x := range rules {
			if x.Match(branch) {
				hit = true
				p.BlockForcePush, p.RequireMR = p.BlockForcePush || x.BlockForcePush, p.RequireMR || x.RequireMR
			}
		}
		del, create := strings.Trim(new, "0") == "", strings.Trim(old, "0") == ""
		msg := ""
		switch {
		case !hit:
		case p.RequireMR:
			msg = "direct pushes are not allowed, open a merge request (git push origin HEAD:refs/for/" + branch + ")"
		case del && p.BlockForcePush:
			msg = "deleting it is not allowed"
		case !del && !create && p.BlockForcePush && exec.Command("git", "merge-base", "--is-ancestor", old, new).Run() != nil:
			msg = "force-pushes (non fast-forward updates) are not allowed"
		}
		if msg != "" {
			fmt.Fprintf(stderr, "gitpit: branch %s is protected: %s\n", branch, msg)
			code = 1
		}
	}
	return code
}
