package ci

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"gitpit/internal/registry"
	"gitpit/internal/repo"
)

// Status values shared by pipelines and jobs.
const (
	Created  = "created"
	Pending  = "pending"
	Running  = "running"
	Success  = "success"
	Failed   = "failed"
	Canceled = "canceled"
	Skipped  = "skipped"
	Manual   = "manual"
)

var (
	ErrNotFound   = errors.New("ci: not found")
	ErrConflict   = errors.New("ci: job is not running on this runner")
	ErrNoPipeline = errors.New("ci: no pipeline to create (no .gitpit-ci.yml, no jobs, or excluded by workflow rules)")
	ErrBadToken   = errors.New("ci: bad token")
	ErrInvalid    = errors.New("ci: invalid input")
)

// Store is the CI server side: pipelines, jobs queue, scheduler, runners, variables, logs, artifacts.
type Store struct {
	DB       *pgxpool.Pool
	Repos    *repo.Store
	Root     string           // GITPIT_DATA_DIR; logs and artifacts live in Root/ci
	Secret   string           // GITPIT_SECRET: derives the CI variable encryption key
	BaseURL  string           // clone URLs and CI_SERVER_URL
	Registry *registry.Server // image publishing for registry_push; nil = disabled

	LostAfter time.Duration // no heartbeat for this long => runner_lost (default 2m)
	TickEvery time.Duration // scheduler safety tick (default 5s)

	wake   *wakeup
	trigCh chan struct{}
	secMu  sync.Mutex // guards secs
	secs   map[int64][]string
}

func NewStore(db *pgxpool.Pool, repos *repo.Store, secret, baseURL string) *Store {
	s := &Store{DB: db, Repos: repos, Root: repos.Root, Secret: secret, BaseURL: baseURL,
		LostAfter: 2 * time.Minute, TickEvery: 5 * time.Second,
		wake: newWakeup(), trigCh: make(chan struct{}, 1), secs: map[int64][]string{}}
	return s
}

// Pipeline is one pipeline run; Jobs is filled by GetPipeline only.
type Pipeline struct {
	ID, RepoID              int64
	Ref, SHA, Source        string
	Status, Error           string
	CreatedBy               *int64
	CreatorName             string // username of CreatedBy, "" if none
	Untrusted, ProtectedRef bool
	CreatedAt               time.Time
	StartedAt, FinishedAt   *time.Time
	Jobs                    []*JobRun
}

// JobSpec is what the runner needs besides repo/pipeline context; stored as jobs.payload.
// Variables hold no secrets: secret repo variables are injected when the job is claimed.
type JobSpec struct {
	Script, BeforeScript, AfterScript []string
	Variables                         map[string]string
	Services                          []string
	CacheKey                          string
	CachePaths                        []string
	ArtifactPaths                     []string
	ArtifactExpire, ArtifactWhen      string
	Environment                       string
	RegistryPush                      []RegistryPush
}

type JobRun struct {
	ID, PipelineID, RepoID int64
	Name, Stage            string
	StageIdx               int
	Status, When           string
	Needs, Tags            []string
	Executor, Image        string
	Spec                   JobSpec
	AllowFailure           bool
	TimeoutSeconds         int
	RetryMax, RetryCount   int
	RunnerID               *int64
	CancelRequested        bool
	ExitCode               *int
	FailureReason          string
	HeartbeatAt            *time.Time
	HasArtifacts           bool
	CreatedAt              time.Time
	StartedAt, FinishedAt  *time.Time
}

const jobCols = `j.id, j.pipeline_id, j.repo_id, j.name, j.stage, j.stage_idx, j.status, j."when", j.needs, j.tags, j.executor,
	j.image, j.payload, j.allow_failure, j.timeout_seconds, j.retry_max, j.retry_count, j.runner_id, j.cancel_requested,
	j.exit_code, j.failure_reason, j.heartbeat_at, j.has_artifacts, j.created_at, j.started_at, j.finished_at`

func scanJob(row pgx.Row) (*JobRun, error) {
	j := &JobRun{}
	err := row.Scan(&j.ID, &j.PipelineID, &j.RepoID, &j.Name, &j.Stage, &j.StageIdx, &j.Status, &j.When, &j.Needs, &j.Tags,
		&j.Executor, &j.Image, &j.Spec, &j.AllowFailure, &j.TimeoutSeconds, &j.RetryMax, &j.RetryCount, &j.RunnerID,
		&j.CancelRequested, &j.ExitCode, &j.FailureReason, &j.HeartbeatAt, &j.HasArtifacts, &j.CreatedAt, &j.StartedAt, &j.FinishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return j, err
}

func (s *Store) jobs(ctx context.Context, q string, args ...any) ([]*JobRun, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+jobCols+` FROM jobs j `+q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*JobRun
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// newToken returns a random token and its storage hash (hex SHA-256).
func newToken(prefix string) (token, hash string) {
	b := make([]byte, 32)
	rand.Read(b)
	token = prefix + hex.EncodeToString(b)
	return token, hashToken(token)
}

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

// JobTokenRepo returns the repo a running job's CI_JOB_TOKEN belongs to (for git fetch auth).
func JobTokenRepo(ctx context.Context, db interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, token string) (int64, error) {
	var id int64
	err := db.QueryRow(ctx, `SELECT repo_id FROM jobs WHERE token_hash=$1 AND status='running'`, hashToken(token)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrBadToken
	}
	return id, err
}
