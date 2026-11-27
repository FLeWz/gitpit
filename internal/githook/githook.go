// Package githook implements `gitpit hook <name>`, the subcommands git runs from a
// repo's hooks/ scripts. It runs inside git, so it must not load full config.
//
// Env contract (set by githttp, and by gitssh later): GITPIT_USER_ID (empty = anonymous),
// GITPIT_USERNAME, GITPIT_REPO_ID, GITPIT_VIA ("http" | "ssh"), GITPIT_DATABASE_URL (inherited).
package githook

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"gitpit/internal/repo"
)

// Run executes hook `args[0]` and returns the process exit code.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer, env func(string) string) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: gitpit hook pre-receive|post-receive|proc-receive")
		return 2
	}
	switch args[0] {
	case "pre-receive":
		// TODO(milestone 10): reject pushes to archived repos / protected branches, enforce size limits.
		return 0
	case "proc-receive":
		// TODO(milestone 10): create/update merge requests for refs/for/* (git proc-receive protocol).
		fmt.Fprintln(stderr, "gitpit: pushing to refs/for/* (merge requests) is not available yet")
		return 1
	case "post-receive":
		postReceive(env, stdin, stderr)
		return 0 // can't fail a push that already landed
	}
	fmt.Fprintf(stderr, "gitpit: unknown hook %q\n", args[0])
	return 2
}

// postReceive updates pushed_at straight in the DB (GITPIT_DATABASE_URL is inherited from the server).
// It also queues CI pipeline triggers (the server turns them into pipelines on NOTIFY gitpit_pipelines).
// TODO(milestone 11): trigger code-nav indexing from here.
func postReceive(env func(string) string, stdin io.Reader, stderr io.Writer) {
	lines, _ := io.ReadAll(io.LimitReader(stdin, 1<<20))
	id, err := strconv.ParseInt(env("GITPIT_REPO_ID"), 10, 64)
	if err != nil || env("GITPIT_DATABASE_URL") == "" {
		return // not pushed through gitpit (e.g. manual push on disk)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, env("GITPIT_DATABASE_URL"))
	if err == nil {
		defer conn.Close(ctx)
		err = repo.MarkPushed(ctx, conn, id)
		if err == nil {
			err = queueTriggers(ctx, conn, id, env("GITPIT_USER_ID"), string(lines))
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, "gitpit: post-receive:", err)
	}
}

var shaRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// queueTriggers records one pipeline trigger per pushed branch/tag (not deletions, not refs/for etc.).
func queueTriggers(ctx context.Context, conn *pgx.Conn, repoID int64, userID, lines string) error {
	uid, _ := strconv.ParseInt(userID, 10, 64) // 0 = anonymous
	n := 0
	for _, l := range strings.Split(lines, "\n") {
		f := strings.Fields(l)
		if len(f) != 3 || !shaRe.MatchString(f[0]) || !shaRe.MatchString(f[1]) || strings.Trim(f[1], "0") == "" ||
			!(strings.HasPrefix(f[2], "refs/heads/") || strings.HasPrefix(f[2], "refs/tags/")) {
			continue
		}
		if _, err := conn.Exec(ctx, `INSERT INTO pipeline_triggers (repo_id, ref, old_sha, new_sha, user_id)
			VALUES ($1,$2,$3,$4,NULLIF($5,0))`, repoID, f[2], f[0], f[1], uid); err != nil {
			return err
		}
		n++
	}
	if n > 0 {
		_, err := conn.Exec(ctx, `SELECT pg_notify('gitpit_pipelines', '')`)
		return err
	}
	return nil
}
