package ci

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"gitpit/internal/git"
	"gitpit/internal/registry"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

const ConfigFile = ".gitpit-ci.yml"

// Placeholders stand in for values only known (or only allowed) when a job is claimed; BuildEnv replaces them.
func placeholder(key string) string { return "\x01" + key + "\x02" }

// NewPipeline describes a pipeline to create. Ref is a full ref (refs/heads/x, refs/tags/x, or any
// ref name for MR pipelines). Before (optional) is the previous tip, used for rules:changes.
type NewPipeline struct {
	Repo     *repo.Repo
	Ref, SHA string
	Before   string
	Source   string // push | web | merge_request_event | schedule
	Vars     map[string]string
	Actor    *user.User
	// Untrusted pipelines (anonymous MRs) never get masked or protected repo variables.
	Untrusted bool
}

// CreatePipeline reads .gitpit-ci.yml at sha, plans the jobs and records the pipeline.
// Config errors are recorded as a failed pipeline carrying the message. Returns ErrNoPipeline when
// there is nothing to run (no config file, workflow rules exclude it, or no jobs match).
func (s *Store) CreatePipeline(ctx context.Context, r *repo.Repo, ref, sha, source string, vars map[string]string, actor *user.User) (*Pipeline, error) {
	return s.Create(ctx, NewPipeline{Repo: r, Ref: ref, SHA: sha, Source: source, Vars: vars, Actor: actor})
}

func (s *Store) Create(ctx context.Context, np NewPipeline) (*Pipeline, error) {
	r, g := np.Repo, s.Repos.Git(np.Repo)
	data, err := readBlob(ctx, g, np.SHA, ConfigFile)
	if errors.Is(err, git.ErrNotFound) {
		return nil, ErrNoPipeline
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", ConfigFile, err)
	}
	var actorID *int64
	if np.Actor != nil {
		actorID = &np.Actor.ID
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	prot := np.Ref == "refs/heads/"+r.DefaultBranch
	if b, ok := strings.CutPrefix(np.Ref, "refs/heads/"); ok && !prot {
		if prot, err = repo.IsProtected(ctx, tx, r.ID, b); err != nil {
			return nil, err
		}
	}
	p := &Pipeline{RepoID: r.ID, Ref: np.Ref, SHA: np.SHA, Source: np.Source, Status: Created, CreatedBy: actorID,
		Untrusted: np.Untrusted, ProtectedRef: prot}
	if np.Actor != nil {
		p.CreatorName = np.Actor.Username
	}
	if err := tx.QueryRow(ctx, `INSERT INTO pipelines (repo_id, ref, sha, source, created_by, untrusted, protected_ref)
		VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING id, created_at`,
		r.ID, np.Ref, np.SHA, np.Source, actorID, p.Untrusted, p.ProtectedRef).Scan(&p.ID, &p.CreatedAt); err != nil {
		return nil, err
	}

	plan, perr := s.plan(ctx, tx, g, np, data, p)
	if perr != nil && !errors.Is(perr, ErrNoPipeline) {
		p.Status, p.Error = Failed, perr.Error()
		if _, err := tx.Exec(ctx, `UPDATE pipelines SET status='failed', error=$2, started_at=now(), finished_at=now() WHERE id=$1`, p.ID, p.Error); err != nil {
			return nil, err
		}
		return p, tx.Commit(ctx)
	}
	if perr != nil {
		return nil, perr // rollback drops the empty pipeline row
	}
	for _, pj := range plan {
		if err := insertJob(ctx, tx, p, pj); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	if err := s.Eval(ctx, p.ID); err != nil {
		return p, fmt.Errorf("schedule pipeline %d: %w", p.ID, err)
	}
	return p, nil
}

func (s *Store) plan(ctx context.Context, tx pgx.Tx, g git.Repo, np NewPipeline, data []byte, p *Pipeline) ([]PlannedJob, error) {
	cfg, err := Parse(data, func(path string) ([]byte, error) { return readBlob(ctx, g, np.SHA, path) })
	if err != nil {
		return nil, err
	}
	vars, err := s.planVars(ctx, tx, np, p, g)
	if err != nil {
		return nil, err
	}
	plan, err := BuildPlan(cfg, vars, changedFiles(ctx, s.Repos.Dir(np.Repo), np.Before, np.SHA))
	if err != nil {
		return nil, err
	}
	if len(plan) == 0 {
		return nil, ErrNoPipeline
	}
	return plan, nil
}

// planVars: repo variables (plain ones as-is, secret ones as placeholders), then caller variables,
// then the predefined CI_* set (which always wins).
func (s *Store) planVars(ctx context.Context, tx pgx.Tx, np NewPipeline, p *Pipeline, g git.Repo) (map[string]string, error) {
	r := np.Repo
	vars := map[string]string{}
	rows, err := tx.Query(ctx, `SELECT key, value_enc, masked OR protected FROM ci_variables WHERE repo_id=$1`, r.ID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var k string
		var enc []byte
		var secret bool
		if err := rows.Scan(&k, &enc, &secret); err != nil {
			rows.Close()
			return nil, err
		}
		if secret {
			vars[k] = placeholder(k)
		} else if vars[k], err = s.decrypt(enc); err != nil {
			rows.Close()
			return nil, err
		}
	}
	rows.Close()
	if rows.Err() != nil {
		return nil, rows.Err()
	}
	for k, v := range np.Vars {
		vars[k] = v
	}
	msg := ""
	if c, err := g.Commit(ctx, np.SHA); err == nil {
		msg = c.Message
	}
	pre := map[string]string{
		"CI": "true", "CI_PIPELINE_ID": fmt.Sprint(p.ID), "CI_PIPELINE_SOURCE": np.Source,
		"CI_COMMIT_SHA": np.SHA, "CI_COMMIT_SHORT_SHA": np.SHA[:min(8, len(np.SHA))],
		"CI_COMMIT_REF_NAME": refShort(np.Ref), "CI_COMMIT_MESSAGE": msg,
		"CI_DEFAULT_BRANCH": r.DefaultBranch, "CI_PROJECT_NAME": r.Name, "CI_PROJECT_PATH": r.Owner + "/" + r.Name,
		"CI_PROJECT_DIR": "/builds/" + r.Owner + "/" + r.Name, "CI_SERVER_URL": strings.TrimRight(s.BaseURL, "/"),
		"CI_JOB_ID": placeholder("CI_JOB_ID"), "CI_JOB_TOKEN": placeholder("CI_JOB_TOKEN"),
		"CI_REPOSITORY_URL": placeholder("CI_REPOSITORY_URL"),
		"CI_REGISTRY":       registryHost(s.BaseURL), "CI_REGISTRY_IMAGE": registryHost(s.BaseURL) + "/" + strings.ToLower(r.Owner+"/"+r.Name),
		"CI_REGISTRY_USER": registry.CIUser, "CI_REGISTRY_PASSWORD": placeholder("CI_JOB_TOKEN"),
	}
	switch {
	case strings.HasPrefix(np.Ref, "refs/heads/"):
		pre["CI_COMMIT_BRANCH"] = refShort(np.Ref)
	case strings.HasPrefix(np.Ref, "refs/tags/"):
		pre["CI_COMMIT_TAG"] = refShort(np.Ref)
	}
	for k, v := range pre {
		vars[k] = v
	}
	return vars, nil
}

func refShort(ref string) string {
	ref = strings.TrimPrefix(ref, "refs/heads/")
	return strings.TrimPrefix(ref, "refs/tags/")
}

func insertJob(ctx context.Context, tx pgx.Tx, p *Pipeline, pj PlannedJob) error {
	status := Created
	if pj.When == "manual" {
		status = Manual
	}
	spec := JobSpec{Script: pj.Script, BeforeScript: pj.BeforeScript, AfterScript: pj.AfterScript, Variables: pj.Variables,
		Services: pj.Services, CacheKey: pj.Cache.Key, CachePaths: pj.Cache.Paths, ArtifactPaths: pj.Artifacts.Paths,
		ArtifactExpire: pj.Artifacts.ExpireIn, ArtifactWhen: pj.Artifacts.When, Environment: pj.Environment, RegistryPush: pj.RegistryPush}
	timeout := int(pj.Timeout.Seconds())
	if timeout <= 0 {
		timeout = 3600
	}
	tags := pj.Tags
	if tags == nil {
		tags = []string{}
	}
	_, err := tx.Exec(ctx, `INSERT INTO jobs (pipeline_id, repo_id, name, stage, stage_idx, status, "when", needs, tags, executor, image,
		payload, allow_failure, timeout_seconds, retry_max) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`,
		p.ID, p.RepoID, pj.Name, pj.Stage, pj.StageIndex, status, pj.When, pj.Needs, tags, pj.Executor, pj.Image,
		spec, pj.AllowFailure, timeout, pj.Retry)
	return err
}

// readBlob reads a repo file at ref, capped at 1 MiB.
func readBlob(ctx context.Context, g git.Repo, ref, path string) ([]byte, error) {
	rc, size, _, err := g.Blob(ctx, ref, path)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	if size > 1<<20 {
		return nil, fmt.Errorf("%s is larger than 1 MiB", path)
	}
	return io.ReadAll(rc)
}

var zeroSHA = regexp.MustCompile(`^0+$`)

// changedFiles lists files changed between before and sha (or by sha alone when before is unknown).
// nil on error: `rules:changes` then simply does not match.
func changedFiles(ctx context.Context, dir, before, sha string) []string {
	args := []string{"-C", dir, "diff-tree", "--no-commit-id", "--name-only", "-r", "--root", "-m", "--first-parent"}
	if before != "" && !zeroSHA.MatchString(before) {
		args = []string{"-C", dir, "diff", "--name-only", before, sha}
	} else {
		args = append(args, sha)
	}
	out, err := exec.CommandContext(ctx, "git", args...).Output()
	if err != nil {
		return nil
	}
	return strings.Fields(string(out))
}

// RunManual creates a "web" pipeline on a branch or tag (short name) with extra variables.
func (s *Store) RunManual(ctx context.Context, r *repo.Repo, ref string, vars map[string]string, actor *user.User) (*Pipeline, error) {
	for k := range vars {
		if !varKeyRe.MatchString(k) || strings.HasPrefix(k, "CI_") {
			return nil, fmt.Errorf("%w: variable name %q", ErrInvalid, k)
		}
	}
	g := s.Repos.Git(r)
	for _, full := range []string{"refs/heads/" + ref, "refs/tags/" + ref} {
		if sha, err := g.ResolveRef(ctx, full); err == nil {
			return s.CreatePipeline(ctx, r, full, sha, "web", vars, actor)
		}
	}
	return nil, fmt.Errorf("%w: unknown branch or tag %q", ErrInvalid, ref)
}

// ProcessTriggers turns queued pipeline_triggers (written by the post-receive hook) into pipelines.
func (s *Store) ProcessTriggers(ctx context.Context) {
	for ctx.Err() == nil {
		n, err := s.processOneTrigger(ctx)
		if err != nil {
			slog.Error("pipeline trigger", "err", err)
			return
		}
		if !n {
			return
		}
	}
}

func (s *Store) processOneTrigger(ctx context.Context) (bool, error) {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var id, repoID int64
	var ref, oldSHA, newSHA string
	var uid, mrID *int64
	err = tx.QueryRow(ctx, `SELECT id, repo_id, ref, old_sha, new_sha, user_id, mr_id FROM pipeline_triggers
		ORDER BY id FOR UPDATE SKIP LOCKED LIMIT 1`).Scan(&id, &repoID, &ref, &oldSHA, &newSHA, &uid, &mrID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// A failed trigger is logged and dropped: retrying a broken config forever helps nobody.
	if err := s.runTrigger(ctx, repoID, ref, oldSHA, newSHA, uid, mrID); err != nil && !errors.Is(err, ErrNoPipeline) {
		slog.Error("create pipeline for push", "repo", repoID, "ref", ref, "err", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM pipeline_triggers WHERE id=$1`, id); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

func (s *Store) runTrigger(ctx context.Context, repoID int64, ref, oldSHA, newSHA string, uid, mrID *int64) error {
	var owner, name string
	if err := s.DB.QueryRow(ctx, `SELECT o.username, r.name FROM repos r JOIN users o ON o.id=r.owner_id WHERE r.id=$1`, repoID).Scan(&owner, &name); err != nil {
		return err // repo deleted meanwhile
	}
	r, err := s.Repos.Get(ctx, nil, owner, name)
	if err != nil {
		return err
	}
	var actor *user.User
	if uid != nil {
		actor, _ = user.ByID(ctx, s.DB, *uid)
	}
	np := NewPipeline{Repo: r, Ref: ref, SHA: newSHA, Before: oldSHA, Source: "push", Actor: actor}
	if mrID != nil { // merge request head: ref is refs/merge-requests/<iid>/head
		var iid int64
		var src, tgt, state, source string
		if err := s.DB.QueryRow(ctx, `SELECT iid, source_branch, target_branch, state, source FROM merge_requests WHERE id=$1`, *mrID).
			Scan(&iid, &src, &tgt, &state, &source); err != nil || state != "open" {
			return err // MR deleted meanwhile (nil) or no longer open
		}
		np.Source, np.Untrusted = "merge_request_event", source == "anonymous"
		np.Vars = map[string]string{"CI_MERGE_REQUEST_IID": fmt.Sprint(iid), "CI_MERGE_REQUEST_SOURCE_BRANCH_NAME": src, "CI_MERGE_REQUEST_TARGET_BRANCH_NAME": tgt}
	}
	_, err = s.Create(ctx, np)
	return err
}
