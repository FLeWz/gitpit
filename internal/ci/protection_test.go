package ci

import (
	"context"
	"testing"

	"gitpit/internal/repo"
)

// Protected variables apply on branches matched by a protection rule, not only on the default branch.
func TestProtectedBranchPipelineIsProtectedRef(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	sha := e.commit(t, map[string]string{ConfigFile: "j: {script: [x]}\n"})
	if err := e.s.Repos.SaveProtection(ctx, e.r, repo.Protection{Pattern: "rel/*"}); err != nil {
		t.Fatal(err)
	}
	for ref, want := range map[string]bool{"refs/heads/main": true, "refs/heads/rel/1": true, "refs/heads/feat": false, "refs/tags/rel/1": false} {
		p, err := e.s.CreatePipeline(ctx, e.r, ref, sha, "push", nil, e.u)
		if err != nil {
			t.Fatal(err)
		}
		if p.ProtectedRef != want {
			t.Errorf("%s: ProtectedRef=%v want %v", ref, p.ProtectedRef, want)
		}
	}
}
