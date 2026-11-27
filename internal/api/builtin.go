package api

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitpit/internal/runner"
	"gitpit/internal/runnerclient"
)

// RunBuiltin runs the in-process runner: it registers like any remote runner (instance registration token,
// deleted right after use) and then drives a runnerclient.Agent against baseURL over HTTP, so
// it exercises exactly the same protocol path. Blocks until stop ends (running jobs are killed via kill).
// The runner row is "builtin-<executors>": it is recreated at every start.
func (a *API) RunBuiltin(stop, kill context.Context, baseURL string, execs map[string]runner.Executor, conc int, workDir, artifactDir string) error {
	names := make([]string, 0, len(execs))
	for n := range execs {
		names = append(names, n)
	}
	sort.Strings(names)
	if err := a.CI.RemoveBuiltinRunners(stop); err != nil {
		return err
	}
	reg, id, err := a.CI.NewRegistrationToken(stop, nil)
	if err != nil {
		return err
	}
	c := &runnerclient.Client{BaseURL: baseURL}
	err = runnerclient.Retry(stop, 20, 250*time.Millisecond, 2*time.Second, func() error { // the listener may still be starting
		_, err := c.Register(stop, reg, "builtin-"+strings.Join(names, "+"), nil, names)
		return err
	})
	a.CI.DeleteRegistrationToken(context.WithoutCancel(stop), id, nil)
	if err != nil {
		return fmt.Errorf("register builtin runner: %w", err)
	}
	(&runnerclient.Agent{Client: c, Executors: execs, Concurrency: conc, WorkDir: workDir, ArtifactDir: artifactDir}).Run(stop, kill)
	return nil
}
