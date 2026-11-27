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
	"strconv"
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
		io.Copy(io.Discard, stdin)
		postReceive(env, stderr)
		return 0 // can't fail a push that already landed
	}
	fmt.Fprintf(stderr, "gitpit: unknown hook %q\n", args[0])
	return 2
}

// postReceive updates pushed_at straight in the DB (GITPIT_DATABASE_URL is inherited from the server).
// TODO(milestone 6/11): trigger CI pipelines and code-nav indexing from here.
func postReceive(env func(string) string, stderr io.Writer) {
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
	}
	if err != nil {
		fmt.Fprintln(stderr, "gitpit: post-receive:", err)
	}
}
