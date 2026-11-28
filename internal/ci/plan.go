package ci

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

// PlannedJob is one concrete job instance of a pipeline (parallel already expanded).
type PlannedJob struct {
	Name         string // "test" or "test 2/3"
	BaseName     string // config job name
	Stage        string
	StageIndex   int
	Image        string
	Script       []string
	BeforeScript []string
	AfterScript  []string
	Variables    map[string]string // fully merged and expanded, incl. CI_JOB_NAME, CI_JOB_STAGE, CI_NODE_*
	Tags         []string
	Needs        []string // planned job names (parallel needs expand to all instances); nil = stage order
	When         string   // on_success | on_failure | always | manual
	AllowFailure bool
	Timeout      time.Duration // 0 = runner default
	Retry        int
	Artifacts    Artifacts
	Cache        Cache
	Services     []string
	Environment  string
	Executor     string         // docker | vm
	RegistryPush []RegistryPush // variables expanded, default tag $CI_COMMIT_SHORT_SHA applied
}

func expand(s string, vars map[string]string) string {
	return os.Expand(s, func(k string) string { return vars[k] })
}

func expandAll(ss []string, vars map[string]string) []string {
	var out []string
	for _, s := range ss {
		out = append(out, expand(s, vars))
	}
	return out
}

func copyMap(ms ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range ms {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

// matchRules returns the first matching rule's `when` ("" never matches, "never" = excluded)
// and whether the rule list matched at all. An empty rule list matches with when="".
func matchRules(rules []Rule, vars map[string]string, changed []string) (when string, viaRule, ok bool) {
	if len(rules) == 0 {
		return "", false, true
	}
	for _, r := range rules {
		if r.expr != nil && !r.expr.Eval(vars) {
			continue
		}
		if len(r.Changes) > 0 && !anyChanged(r.Changes, changed) {
			continue
		}
		if r.When == "never" {
			return "", true, false
		}
		return r.When, true, true
	}
	return "", true, false
}

func globRe(g string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(g); i++ {
		switch {
		case strings.HasPrefix(g[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(g[i:], "**"):
			b.WriteString(".*")
			i++
		case g[i] == '*':
			b.WriteString("[^/]*")
		case g[i] == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(g[i])))
		}
	}
	return regexp.MustCompile(b.String() + "$")
}

func anyChanged(globs, files []string) bool {
	for _, g := range globs {
		re := globRe(g)
		for _, f := range files {
			if re.MatchString(f) {
				return true
			}
		}
	}
	return false
}

// BuildPlan applies workflow:rules and job rules and expands parallel jobs.
// vars are pipeline variables (predefined + user supplied); they override YAML variables.
// A nil plan with nil error means the workflow rules excluded the pipeline.
// shortcut: needs on a job excluded by rules is dropped (GitLab would error); revisit if users need `optional`.
func BuildPlan(cfg *Config, vars map[string]string, changedFiles []string) ([]PlannedJob, error) {
	base := copyMap(cfg.Variables, vars)
	if len(cfg.Workflow) > 0 {
		if _, _, ok := matchRules(cfg.Workflow, base, changedFiles); !ok {
			return nil, nil
		}
	}
	stageIdx := map[string]int{}
	for i, s := range cfg.Stages {
		stageIdx[s] = i
	}
	var plan []PlannedJob
	instances := map[string][]string{} // base name -> planned names
	for _, j := range cfg.Jobs {
		when, viaRule, ok := matchRules(j.Rules, base, changedFiles)
		if !ok {
			continue
		}
		if when == "" {
			when = j.When
		}
		if when == "" {
			when = "on_success"
		}
		allow := when == "manual" && !viaRule // GitLab: manual jobs don't block unless via rules
		if j.AllowFailure != nil {
			allow = *j.AllowFailure
		}
		n := max(j.Parallel, 1)
		for i := 1; i <= n; i++ {
			jv := copyMap(cfg.Variables, j.Variables, vars)
			jv["CI_JOB_NAME"], jv["CI_JOB_STAGE"] = j.Name, j.Stage
			name := j.Name
			if j.Parallel > 0 {
				name = fmt.Sprintf("%s %d/%d", j.Name, i, n)
				jv["CI_NODE_INDEX"], jv["CI_NODE_TOTAL"] = fmt.Sprint(i), fmt.Sprint(n)
			}
			for pass := 0; pass < 10; pass++ { // resolve chained references; bounded against cycles
				for k, v := range jv {
					jv[k] = expand(v, jv)
				}
			}
			image := firstNonEmpty(j.Image, cfg.Default.Image)
			pj := PlannedJob{
				Name: name, BaseName: j.Name, Stage: j.Stage, StageIndex: stageIdx[j.Stage],
				Image:        expand(image, jv),
				Script:       j.Script,
				BeforeScript: cfg.Default.BeforeScript, AfterScript: cfg.Default.AfterScript,
				Variables: jv, Tags: expandAll(firstList(j.Tags, cfg.Default.Tags), jv),
				When: when, AllowFailure: allow, Timeout: j.Timeout, Retry: j.Retry,
				Artifacts: j.Artifacts, Cache: j.Cache,
				Services: expandAll(j.Services, jv), Environment: expand(j.Environment, jv),
				Executor: firstNonEmpty(j.Executor, "docker"),
			}
			if j.hasBeforeScript {
				pj.BeforeScript = j.BeforeScript
			}
			if j.hasAfterScript {
				pj.AfterScript = j.AfterScript
			}
			pj.Artifacts.Paths = expandAll(j.Artifacts.Paths, jv)
			for _, rp := range j.RegistryPush {
				pj.RegistryPush = append(pj.RegistryPush, rp.expand(jv))
			}
			pj.Cache.Key = expand(j.Cache.Key, jv)
			pj.Cache.Paths = expandAll(j.Cache.Paths, jv)
			if j.Needs != nil {
				pj.Needs = []string{} // non-nil: DAG job even with no deps
			}
			plan = append(plan, pj)
			instances[j.Name] = append(instances[j.Name], name)
		}
	}
	needs := map[string][]string{}
	for _, j := range cfg.Jobs {
		needs[j.Name] = j.Needs
	}
	for k := range plan {
		for _, n := range needs[plan[k].BaseName] {
			plan[k].Needs = append(plan[k].Needs, instances[n]...)
		}
	}
	// stable order: by stage, then file order
	sortByStage(plan)
	return plan, nil
}

func sortByStage(p []PlannedJob) {
	for i := 1; i < len(p); i++ { // insertion sort is stable and plans are small
		for j := i; j > 0 && p[j].StageIndex < p[j-1].StageIndex; j-- {
			p[j], p[j-1] = p[j-1], p[j]
		}
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func firstList(a, b []string) []string {
	if a != nil {
		return a
	}
	return b
}

func finished(s string) bool {
	return s == "success" || s == "failed" || s == "canceled" || s == "skipped"
}

// Resolve inspects jobs still `created` (or absent from statuses) and reports which may become
// pending and which must become skipped because their when/dependency condition can no longer hold.
// Jobs with When=="manual" are never returned as ready: the scheduler creates them as `manual`.
// A dependency in `manual` status with AllowFailure does not block (GitLab); otherwise it blocks.
func Resolve(plan []PlannedJob, statuses map[string]string) (ready, skipped []string) {
	byName := map[string]*PlannedJob{}
	for i := range plan {
		byName[plan[i].Name] = &plan[i]
	}
	for _, j := range plan {
		if s := statuses[j.Name]; s != "" && s != "created" {
			continue
		}
		deps := j.Needs
		if j.Needs == nil {
			for _, o := range plan {
				if o.StageIndex < j.StageIndex {
					deps = append(deps, o.Name)
				}
			}
		}
		done, failed := true, false
		for _, d := range deps {
			s, dj := statuses[d], byName[d]
			switch {
			case finished(s):
				if s == "canceled" || s == "failed" && !dj.AllowFailure {
					failed = true
				}
			case s == "manual" && dj.AllowFailure: // non-blocking, counts as not run
			default:
				done = false
			}
		}
		if !done {
			continue
		}
		var ok bool
		switch j.When {
		case "always", "manual":
			ok = true
		case "on_failure":
			ok = failed
		default:
			ok = !failed
		}
		switch {
		case !ok:
			skipped = append(skipped, j.Name)
		case j.When != "manual":
			ready = append(ready, j.Name)
		}
	}
	return
}

// Ready returns the jobs that may become pending now.
func Ready(plan []PlannedJob, statuses map[string]string) []string {
	r, _ := Resolve(plan, statuses)
	return r
}
