// Package githook implements `gitpit hook <name>`, the subcommands git runs from a
// repo's hooks/ scripts. It runs inside git, so it must not load full config.
//
// Env contract (set by githttp and gitssh): GITPIT_USER_ID (empty = anonymous),
// GITPIT_USERNAME, GITPIT_REPO_ID, GITPIT_VIA ("http" | "ssh"); inherited from the server process:
// GITPIT_DATABASE_URL, GITPIT_BASE_URL (for URLs printed to the pusher).
package githook

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"gitpit/internal/git"
	"gitpit/internal/mr"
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
		// TODO(milestone 12): protected branches, size limits.
		if anonymous(env) {
			return anonPreReceive(stdin, stderr)
		}
		in, _ := io.ReadAll(io.LimitReader(stdin, 1<<20))
		return max(preReceive(strings.NewReader(string(in)), stderr), checkProtection(env, string(in), stderr))
	case "proc-receive":
		return procReceive(env, stdin, stdout, stderr)
	case "post-receive":
		postReceive(env, stdin, stderr)
		return 0 // can't fail a push that already landed
	}
	fmt.Fprintf(stderr, "gitpit: unknown hook %q\n", args[0])
	return 2
}

// postReceive updates pushed_at straight in the DB (GITPIT_DATABASE_URL is inherited from the server).
// It also queues CI pipeline triggers (the server turns them into pipelines on NOTIFY gitpit_pipelines).
// It also queues code-nav indexing triggers (consumed on NOTIFY gitpit_index; only default-branch pushes are indexed).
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
		if err == nil {
			err = syncMRs(ctx, conn, env, id, string(lines))
		}
		if err == nil {
			err = queueIndex(ctx, conn, id, string(lines))
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, "gitpit: post-receive:", err)
	}
}

// queueIndex records one code-nav index trigger per pushed branch (the server filters for the default branch).
func queueIndex(ctx context.Context, conn *pgx.Conn, repoID int64, lines string) error {
	n := 0
	for _, l := range strings.Split(lines, "\n") {
		f := strings.Fields(l)
		if len(f) != 3 || !shaRe.MatchString(f[1]) || strings.Trim(f[1], "0") == "" || !strings.HasPrefix(f[2], "refs/heads/") {
			continue
		}
		if _, err := conn.Exec(ctx, `INSERT INTO index_triggers (repo_id, ref, new_sha) VALUES ($1,$2,$3)`, repoID, f[2], f[1]); err != nil {
			return err
		}
		n++
	}
	if n > 0 {
		_, err := conn.Exec(ctx, `SELECT pg_notify('gitpit_index', '')`)
		return err
	}
	return nil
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

// preReceive rejects direct writes to refs/merge-requests/* (the server owns them) and refs/for/* when
// git would not hand them to proc-receive (receive.procReceiveRefs lost), which would create a real ref.
// Pushes through proc-receive also list refs/for/* here, so those pass.
func preReceive(stdin io.Reader, stderr io.Writer) int {
	lines, _ := io.ReadAll(io.LimitReader(stdin, 1<<20))
	code := 0
	procRefs := ""
	for _, l := range strings.Split(string(lines), "\n") {
		f := strings.Fields(l)
		if len(f) != 3 {
			continue
		}
		switch {
		case strings.HasPrefix(f[2], "refs/merge-requests/"):
			fmt.Fprintf(stderr, "gitpit: %s is managed by the server and cannot be pushed to\n", f[2])
			code = 1
		case strings.HasPrefix(f[2], "refs/for/"):
			if procRefs == "" {
				out, _ := exec.Command("git", "config", "--get-all", "receive.procReceiveRefs").Output()
				procRefs = "\n" + string(out)
			}
			if !strings.Contains(procRefs, "\nrefs/for\n") {
				fmt.Fprintf(stderr, "gitpit: %s cannot be written directly\n", f[2])
				code = 1
			}
		}
	}
	return code
}

// syncMRs moves open web merge requests whose source branch was just pushed to the new tip (and queues their pipeline).
func syncMRs(ctx context.Context, conn *pgx.Conn, env func(string) string, repoID int64, lines string) error {
	var branches []string
	for _, l := range strings.Split(lines, "\n") {
		if f := strings.Fields(l); len(f) == 3 && strings.HasPrefix(f[2], "refs/heads/") && strings.Trim(f[1], "0") != "" {
			branches = append(branches, strings.TrimPrefix(f[2], "refs/heads/"))
		}
	}
	if len(branches) == 0 {
		return nil
	}
	rows, err := conn.Query(ctx, `SELECT DISTINCT source_branch FROM merge_requests WHERE repo_id=$1 AND state='open' AND source_branch = ANY($2)`, repoID, branches)
	if err != nil {
		return err
	}
	hit, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(hit) == 0 {
		return err
	}
	pool, err := pgxpool.New(ctx, env("GITPIT_DATABASE_URL"))
	if err != nil {
		return err
	}
	defer pool.Close()
	rp, err := (&repo.Store{DB: pool}).GetByID(ctx, nil, repoID)
	if err != nil {
		return err
	}
	dir := env("GIT_DIR")
	if dir == "" {
		dir = "."
	}
	st := &mr.Store{DB: pool, Git: func(*repo.Repo) git.Repo { return git.Repo{Dir: dir} }}
	for _, b := range hit {
		if err := st.SyncBranch(ctx, rp, b); err != nil {
			return err
		}
	}
	return nil
}
