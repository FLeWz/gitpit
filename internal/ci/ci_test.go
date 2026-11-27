package ci

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

const specExample = `
stages: [build, test, deploy]

variables:
  GO_VERSION: "1.23"

default:
  image: golang:${GO_VERSION}-alpine

build:
  stage: build
  script:
    - go build -o app ./...
  artifacts:
    paths: [app]
    expire_in: 1 week

test:
  stage: test
  script: go test ./...
  cache:
    key: go-mod
    paths: [/go/pkg/mod]

integration:
  stage: test
  executor: vm
  image: ubuntu-24.04          # name of a base image in /data/vm/images
  script:
    - ./scripts/integration.sh

deploy:
  stage: deploy
  script: ./deploy.sh
  rules:
    - if: '$CI_COMMIT_BRANCH == $CI_DEFAULT_BRANCH'
      when: manual
  environment: production
`

func mustParse(t *testing.T, y string, r func(string) ([]byte, error)) *Config {
	t.Helper()
	cfg, err := Parse([]byte(y), r)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return cfg
}

func TestSpecExample(t *testing.T) {
	cfg := mustParse(t, specExample, nil)
	plan, err := BuildPlan(cfg, map[string]string{"CI_COMMIT_BRANCH": "main", "CI_DEFAULT_BRANCH": "main"}, nil)
	if err != nil || len(plan) != 4 {
		t.Fatalf("plan %v %v", plan, err)
	}
	by := map[string]PlannedJob{}
	for _, j := range plan {
		by[j.Name] = j
	}
	if by["build"].Image != "golang:1.23-alpine" || by["build"].Executor != "docker" || by["build"].Artifacts.ExpireIn != "1 week" {
		t.Errorf("build: %+v", by["build"])
	}
	if by["integration"].Executor != "vm" || by["integration"].Image != "ubuntu-24.04" {
		t.Errorf("integration: %+v", by["integration"])
	}
	if d := by["deploy"]; d.When != "manual" || d.AllowFailure || d.Environment != "production" {
		t.Errorf("deploy: %+v", d)
	}
	if !reflect.DeepEqual(by["test"].Script, []string{"go test ./..."}) {
		t.Errorf("script %v", by["test"].Script)
	}
	// not on default branch: deploy rule does not match
	plan, _ = BuildPlan(cfg, map[string]string{"CI_COMMIT_BRANCH": "dev", "CI_DEFAULT_BRANCH": "main"}, nil)
	if len(plan) != 3 {
		t.Errorf("want 3 jobs off default branch, got %v", names(plan))
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct{ name, yaml, want string }{
		{"unknown top", "build:\n  script: x\nfoo: bar\n", `line 3: "foo"`},
		{"unknown job key", "a:\n  script: x\n  bogus: 1\n", `line 3: "bogus": unknown keyword`},
		{"unknown default key", "default:\n  retry: 1\n", `line 2: "retry"`},
		{"unknown artifacts key", "a:\n  script: x\n  artifacts:\n    foo: 1\n", `line 4: "foo"`},
		{"bad stage", "a:\n  script: x\n  stage: nope\n", `stage "nope"`},
		{"needs unknown", "a:\n  script: x\n  needs: [zz]\n", `needs unknown job "zz"`},
		{"needs later stage", "a:\n  script: x\n  stage: build\n  needs: [b]\nb:\n  script: x\n  stage: test\n", `later stage`},
		{"needs cycle", "a:\n  script: x\n  needs: [b]\nb:\n  script: x\n  needs: [a]\n", `needs cycle`},
		{"extends unknown", "a:\n  script: x\n  extends: .nope\n", `unknown job ".nope"`},
		{"extends cycle", ".a:\n  extends: .b\n.b:\n  extends: .a\nj:\n  script: x\n  extends: .a\n", `extends cycle`},
		{"bad when", "a:\n  script: x\n  when: sometimes\n", `line 3: "when"`},
		{"never not for job", "a:\n  script: x\n  when: never\n", `invalid value "never"`},
		{"bad rule when", "a:\n  script: x\n  rules:\n    - when: weird\n", `rules:when`},
		{"bad rule key", "a:\n  script: x\n  rules:\n    - exists: x\n", `"exists"`},
		{"bad rule expr", "a:\n  script: x\n  rules:\n    - if: '$A =='\n", `syntax error`},
		{"bad executor", "a:\n  script: x\n  executor: k8s\n", `line 3: "executor"`},
		{"services on vm", "a:\n  script: x\n  executor: vm\n  services: [redis]\n", `docker executor`},
		{"include dotdot", "include: ../x.yml\na:\n  script: x\n", `inside the repo`},
		{"include absolute", "include:\n  - local: /etc/passwd\na:\n  script: x\n", `inside the repo`},
		{"include missing", "include: nope.yml\na:\n  script: x\n", `cannot read`},
		{"no script", "a:\n  stage: test\n", `no script`},
		{"bad retry", "a:\n  script: x\n  retry: 5\n", `"retry"`},
		{"bad parallel", "a:\n  script: x\n  parallel: 0\n", `"parallel"`},
		{"bad timeout", "a:\n  script: x\n  timeout: soon\n", `"timeout"`},
		{"bad bool", "a:\n  script: x\n  allow_failure: maybe\n", `"allow_failure"`},
		{"bad artifacts when", "a:\n  script: x\n  artifacts:\n    when: never\n", `artifacts:when`},
		{"job not mapping", "a: 5\n", `line 1: "a"`},
		{"yaml syntax", "a: [\n", `line`},
		{"empty", "", `non-empty mapping`},
		{"unknown workflow key", "workflow:\n  foo: 1\n", `"foo"`},
		{"unknown include type", "include:\n  - remote: http://x\na:\n  script: x\n", `unsupported include`},
	}
	resolver := func(string) ([]byte, error) { return nil, errors.New("not found") }
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.yaml), resolver)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("want error containing %q, got %v", tt.want, err)
			}
			if len(Lint([]byte(tt.yaml), resolver)) == 0 {
				t.Error("Lint returned nothing")
			}
		})
	}
}

func TestLintMultipleAndValid(t *testing.T) {
	errs := Lint([]byte("a:\n  script: x\n  bogus: 1\n  stage: nope\n"), nil)
	if len(errs) != 2 {
		t.Fatalf("want 2 errors, got %v", errs)
	}
	var e *Error
	if !errors.As(errs[0], &e) || e.Line != 3 || e.Key != "bogus" {
		t.Errorf("got %#v", errs[0])
	}
	if errs := Lint([]byte(specExample), nil); errs != nil {
		t.Errorf("valid config: %v", errs)
	}
}

func TestParseFeatures(t *testing.T) {
	files := map[string]string{"ci/extra.yml": "lint:\n  script: golint\n  stage: test\nvariables:\n  X: inc\n"}
	resolver := func(p string) ([]byte, error) {
		if s, ok := files[p]; ok {
			return []byte(s), nil
		}
		return nil, errors.New("missing")
	}
	cfg := mustParse(t, `
include:
  - local: ci/extra.yml
variables:
  X: main
.base: &base
  image: alpine
  tags: [t1]
  before_script: [echo base]
  variables: {A: "1", B: "2"}
  timeout: 1 hour 30 minutes
job:
  <<: *base
  extends: .base
  script: [one, two]
  variables: {B: "3"}
  retry: 2
  needs: []
`, resolver)
	if len(cfg.Jobs) != 2 || cfg.Variables["X"] != "main" {
		t.Fatalf("jobs=%d vars=%v", len(cfg.Jobs), cfg.Variables)
	}
	var job *Job
	for _, j := range cfg.Jobs {
		if j.Name == "job" {
			job = j
		}
	}
	if job.Image != "alpine" || job.Variables["A"] != "1" || job.Variables["B"] != "3" || job.Timeout != 90*time.Minute ||
		job.Retry != 2 || len(job.Script) != 2 || job.Needs == nil {
		t.Errorf("job %+v", job)
	}
	if !reflect.DeepEqual(cfg.Stages, []string{"build", "test", "deploy"}) {
		t.Errorf("default stages %v", cfg.Stages)
	}
}

func TestExpr(t *testing.T) {
	vars := map[string]string{"A": "a", "B": "b", "EMPTY": "", "REF": "release/1.2", "N": "5"}
	tests := []struct {
		expr string
		want bool
	}{
		{`$A`, true}, {`$EMPTY`, false}, {`$MISSING`, false},
		{`$A == "a"`, true}, {`$A == 'b'`, false}, {`$A != "b"`, true}, {`"a" == $A`, true}, {`$A == $B`, false},
		{`$REF =~ /^release\//`, true}, {`$REF =~ /^hotfix/`, false}, {`$REF !~ /^hotfix/`, true}, {`$REF !~ /release/`, false},
		{`$N =~ /^\d+$/`, true}, {`$REF =~ /a\/b|\.2$/`, true},
		{`$A && $B`, true}, {`$A && $EMPTY`, false}, {`$EMPTY || $B`, true}, {`$EMPTY || $EMPTY`, false},
		// && binds tighter than ||
		{`$A || $EMPTY && $EMPTY`, true}, {`($A || $EMPTY) && $EMPTY`, false}, {`$EMPTY && $EMPTY || $A`, true},
		{`(($A))`, true}, {`($A == "a" && ($B == "x" || $B == "b"))`, true},
		{`$A=="a"&&$B=="b"`, true},
	}
	for _, tt := range tests {
		e, err := ParseExpr(tt.expr)
		if err != nil {
			t.Errorf("%s: %v", tt.expr, err)
			continue
		}
		if got := e.Eval(vars); got != tt.want {
			t.Errorf("%s = %v, want %v", tt.expr, got, tt.want)
		}
	}
}

func TestExprErrors(t *testing.T) {
	tests := []struct {
		expr string
		pos  int
	}{
		{``, 0}, {`$`, 0}, {`$A ==`, 5}, {`$A == "x`, 6}, {`($A`, 3}, {`$A)`, 2}, {`$A $B`, 3},
		{`$A =~ "x"`, 6}, {`$A =~ /x`, 6}, {`$A =~ /(/`, 6}, {`$A & $B`, 3}, {`$A && `, 6},
		{`/x/ == $A`, 0}, {`$A == /x/`, 6}, {`$A < 1`, 3}, {`!$A`, 0}, {`$A == 1`, 6},
	}
	for _, tt := range tests {
		_, err := ParseExpr(tt.expr)
		var se *SyntaxError
		if !errors.As(err, &se) {
			t.Errorf("%q: want SyntaxError, got %v", tt.expr, err)
		} else if se.Pos != tt.pos {
			t.Errorf("%q: pos %d, want %d (%v)", tt.expr, se.Pos, tt.pos, err)
		}
	}
}

func names(p []PlannedJob) []string {
	var n []string
	for _, j := range p {
		n = append(n, j.Name)
	}
	return n
}

func TestPlanRulesParallelVars(t *testing.T) {
	cfg := mustParse(t, `
variables:
  BASE: reg.io
  IMG: ${BASE}/app
workflow:
  rules:
    - if: '$CI_COMMIT_TAG'
      when: never
    - when: always
build:
  stage: build
  image: $IMG:v1
  variables: {MODE: "m-$CI_NODE_INDEX"}
  parallel: 3
  script: [x]
test:
  needs: [build]
  script: [x]
docs:
  script: [x]
  rules:
    - changes: ["docs/**/*", "*.md"]
    - when: never
manualjob:
  stage: deploy
  when: manual
  script: [x]
alwaysfail:
  stage: deploy
  allow_failure: true
  retry: 1
  timeout: 10m
  tags: [gpu]
  script: [x]
  rules:
    - if: '$CI_PIPELINE_SOURCE == "web" || $FORCE'
`, nil)
	plan, err := BuildPlan(cfg, map[string]string{"CI_PIPELINE_SOURCE": "push", "BASE": "override.io"}, []string{"docs/a/b.txt"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"build 1/3", "build 2/3", "build 3/3", "test", "docs", "manualjob"}
	if !reflect.DeepEqual(names(plan), want) {
		t.Fatalf("names %v", names(plan))
	}
	b2 := plan[1]
	if b2.Variables["CI_NODE_INDEX"] != "2" || b2.Variables["CI_NODE_TOTAL"] != "3" || b2.Variables["MODE"] != "m-2" ||
		b2.Image != "override.io/app:v1" || b2.Variables["CI_JOB_NAME"] != "build" || b2.Variables["CI_JOB_STAGE"] != "build" {
		t.Errorf("build 2/3: %+v", b2)
	}
	if !reflect.DeepEqual(plan[3].Needs, []string{"build 1/3", "build 2/3", "build 3/3"}) {
		t.Errorf("needs %v", plan[3].Needs)
	}
	if plan[0].Needs != nil || plan[3].StageIndex != 1 {
		t.Errorf("stage info %+v", plan[3])
	}
	if m := plan[5]; m.When != "manual" || !m.AllowFailure {
		t.Errorf("manual %+v", m)
	}

	if p, _ := BuildPlan(cfg, map[string]string{"CI_COMMIT_TAG": "v1"}, nil); p != nil {
		t.Errorf("workflow never: %v", names(p))
	}
	p, _ := BuildPlan(cfg, map[string]string{"FORCE": "1"}, []string{"main.go"})
	if got := names(p); !reflect.DeepEqual(got, []string{"build 1/3", "build 2/3", "build 3/3", "test", "manualjob", "alwaysfail"}) {
		t.Errorf("force: %v", got)
	}
	af := p[5]
	if !af.AllowFailure || af.Retry != 1 || af.Timeout != 10*time.Minute || !reflect.DeepEqual(af.Tags, []string{"gpu"}) {
		t.Errorf("alwaysfail %+v", af)
	}
}

func TestPlanDefaults(t *testing.T) {
	cfg := mustParse(t, `
default:
  image: img:$V
  before_script: [pre]
  after_script: [post]
  tags: [dt]
variables: {V: "1"}
a:
  script: [x]
b:
  script: [x]
  before_script: []
  tags: [bt]
  rules:
    - if: '$V == "1"'
      when: manual
`, nil)
	plan, _ := BuildPlan(cfg, nil, nil)
	a, b := plan[0], plan[1]
	if a.Image != "img:1" || a.BeforeScript[0] != "pre" || a.AfterScript[0] != "post" || a.Tags[0] != "dt" || a.When != "on_success" {
		t.Errorf("a %+v", a)
	}
	if len(b.BeforeScript) != 0 || b.Tags[0] != "bt" || b.When != "manual" || b.AllowFailure {
		t.Errorf("b %+v", b)
	}
}

func TestReady(t *testing.T) {
	mk := func(name string, stage int, when string, allow bool) PlannedJob {
		return PlannedJob{Name: name, Stage: name, StageIndex: stage, When: when, AllowFailure: allow}
	}
	plan := []PlannedJob{
		mk("b", 0, "on_success", false),
		mk("b2", 0, "on_success", true),
		mk("t", 1, "on_success", false),
		mk("tf", 1, "on_failure", false),
		mk("ta", 1, "always", false),
		mk("tm", 1, "manual", false),
		mk("dag", 1, "on_success", false),
		mk("root", 1, "on_success", false),
		mk("d", 2, "on_success", false),
	}
	plan[6].Needs = []string{"b2"}
	plan[7].Needs = []string{}
	ok := func(over map[string]string) map[string]string {
		m := map[string]string{"b": "success", "b2": "success", "root": "success", "dag": "success"}
		for k, v := range over {
			m[k] = v
		}
		return m
	}
	tests := []struct {
		name    string
		st      map[string]string
		ready   []string
		skipped []string
	}{
		{"start", nil, []string{"b", "b2", "root"}, nil},
		{"stage 0 running", map[string]string{"b": "running", "b2": "success", "root": "pending"}, []string{"dag"}, nil},
		{"stage 0 ok", ok(nil), []string{"t", "ta"}, []string{"tf"}},
		{"failure", ok(map[string]string{"b": "failed"}), []string{"tf", "ta"}, []string{"t"}},
		{"allowed failure", ok(map[string]string{"b2": "failed"}), []string{"t", "ta"}, []string{"tf"}},
		{"canceled", ok(map[string]string{"b": "canceled"}), []string{"tf", "ta"}, []string{"t"}},
		{"skipped dep is ok", ok(map[string]string{"b": "skipped", "b2": "skipped", "dag": "skipped"}), []string{"t", "ta"}, []string{"tf"}},
		{"stage 1 pending", ok(map[string]string{"t": "pending", "tf": "skipped", "ta": "success", "tm": "manual"}), nil, nil},
		{"manual blocks next stage", ok(map[string]string{"t": "success", "tf": "skipped", "ta": "success", "tm": "manual"}), nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, s := Resolve(plan, tt.st)
			if len(r)+len(tt.ready) > 0 && !reflect.DeepEqual(r, tt.ready) {
				t.Errorf("ready %v want %v", r, tt.ready)
			}
			if len(s)+len(tt.skipped) > 0 && !reflect.DeepEqual(s, tt.skipped) {
				t.Errorf("skipped %v want %v", s, tt.skipped)
			}
			if !reflect.DeepEqual(Ready(plan, tt.st), r) {
				t.Error("Ready != Resolve ready")
			}
		})
	}
	plan2 := []PlannedJob{mk("m", 0, "manual", true), mk("n", 1, "on_success", false)}
	if r := Ready(plan2, map[string]string{"m": "manual"}); !reflect.DeepEqual(r, []string{"n"}) {
		t.Errorf("allowed manual: %v", r)
	}
	plan2[0].AllowFailure = false
	if r := Ready(plan2, map[string]string{"m": "manual"}); len(r) != 0 {
		t.Errorf("blocking manual: %v", r)
	}
}
