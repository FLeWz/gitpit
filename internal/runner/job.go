// Package runner executes CI jobs (docker or QEMU VM). No DB, no HTTP.
package runner

import (
	"context"
	"io"
	"time"
)

type Service struct {
	Image string
	Alias string // empty = derived from image name
}

type Cache struct {
	Key   string
	Paths []string // relative to the project dir; shell globs allowed
}

// Job is everything an executor needs; the runner client fills it from the job payload.
type Job struct {
	ID                  int64
	Image               string // docker image, or VM base image name (file <name>.qcow2)
	Executor            string
	Services            []Service
	Script              []string // before_script + script
	AfterScript         []string
	Variables           map[string]string
	SecretValues        []string // masked in the log
	CloneURL            string   // contains the job token (also masked)
	Ref, SHA            string
	ProjectPath         string // owner/repo
	Timeout             time.Duration
	MemoryBytes         int64
	CPUs                float64
	Cache               Cache
	ArtifactPaths       []string
	DependencyArtifacts []string // host paths of zip files to extract into the project dir
	UseDockerInDocker   bool
}

type Executor interface {
	Name() string // "docker" | "vm"
	Available(ctx context.Context) error
	Run(ctx context.Context, job *Job, log io.Writer) (exitCode int, err error)
}
