// Package ci holds the pure logic of .gitpit-ci.yml: parsing, validation, rules and planning.
package ci

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Error is a config error naming the offending key and line.
type Error struct {
	File string // include file, empty for the main file
	Key  string
	Line int
	Msg  string
}

func (e *Error) Error() string {
	s := fmt.Sprintf("line %d", e.Line)
	if e.File != "" {
		s = e.File + ": " + s
	}
	if e.Key != "" {
		s += fmt.Sprintf(": %q", e.Key)
	}
	return s + ": " + e.Msg
}

type Rule struct {
	If      string
	Changes []string
	When    string // "" = unset
	expr    *Expr
}

type Artifacts struct {
	Paths    []string
	ExpireIn string
	When     string
}

type Cache struct {
	Key   string
	Paths []string
}

type Default struct {
	Image        string
	BeforeScript []string
	AfterScript  []string
	Tags         []string
}

type Job struct {
	Name         string
	Stage        string
	Image        string
	Script       []string
	BeforeScript []string
	AfterScript  []string
	Variables    map[string]string
	Tags         []string
	Needs        []string
	Rules        []Rule
	When         string
	AllowFailure *bool
	Timeout      time.Duration
	Retry        int
	Artifacts    Artifacts
	Cache        Cache
	Services     []string
	Parallel     int
	Environment  string
	Executor     string
	RegistryPush []RegistryPush // Gitpit extension: publish an image tar from this job's artifacts
	Line         int

	hasBeforeScript, hasAfterScript bool
}

type Config struct {
	Stages    []string
	Variables map[string]string
	Default   Default
	Workflow  []Rule
	Jobs      []*Job // non-hidden jobs in file order
}

var defaultStages = []string{"build", "test", "deploy"}

type kv struct {
	k, v *yaml.Node
	file string
}

func deref(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

// pairs lists mapping entries, expanding `<<` merge keys (explicit keys win).
func pairs(n *yaml.Node, file string) []kv {
	n = deref(n)
	var out []kv
	var merged []kv
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if k.Value == "<<" {
			if m := deref(v); m.Kind == yaml.MappingNode {
				merged = append(merged, pairs(m, file)...)
			}
			continue
		}
		out = append(out, kv{k, v, file})
	}
	return mergePairs(merged, out)
}

// mergePairs overlays over on base; "variables" maps are merged key by key.
func mergePairs(base, over []kv) []kv {
	out := append([]kv(nil), base...)
	for _, o := range over {
		replaced := false
		for i, b := range out {
			if b.k.Value != o.k.Value {
				continue
			}
			if o.k.Value == "variables" && deref(b.v).Kind == yaml.MappingNode && deref(o.v).Kind == yaml.MappingNode {
				// synthesize a merged mapping node
				m := &yaml.Node{Kind: yaml.MappingNode, Line: o.v.Line}
				for _, p := range mergePairs(pairs(b.v, b.file), pairs(o.v, o.file)) {
					m.Content = append(m.Content, p.k, p.v)
				}
				o.v = m
			}
			out[i], replaced = o, true
			break
		}
		if !replaced {
			out = append(out, o)
		}
	}
	return out
}

type parser struct {
	file string
	errs []error
}

func (p *parser) fail(n *yaml.Node, key, format string, a ...any) {
	line := 0
	if n != nil {
		line = n.Line
	}
	p.errs = append(p.errs, &Error{File: p.file, Key: key, Line: line, Msg: fmt.Sprintf(format, a...)})
}

func (p *parser) str(n *yaml.Node, key string) string {
	if n = deref(n); n.Kind != yaml.ScalarNode {
		p.fail(n, key, "must be a string")
		return ""
	}
	return n.Value
}

func (p *parser) boolean(n *yaml.Node, key string) *bool {
	var b bool
	if err := deref(n).Decode(&b); err != nil {
		p.fail(n, key, "must be true or false")
		return nil
	}
	return &b
}

func (p *parser) integer(n *yaml.Node, key string) int {
	var i int
	if err := deref(n).Decode(&i); err != nil {
		p.fail(n, key, "must be an integer")
	}
	return i
}

// list accepts a scalar or a sequence of scalars.
func (p *parser) list(n *yaml.Node, key string) []string {
	if n = deref(n); n.Kind == yaml.ScalarNode {
		return []string{n.Value}
	} else if n.Kind != yaml.SequenceNode {
		p.fail(n, key, "must be a string or a list of strings")
		return nil
	}
	out := []string{}
	for _, c := range n.Content {
		out = append(out, p.str(c, key))
	}
	return out
}

func (p *parser) mapping(n *yaml.Node, key string) []kv {
	if n = deref(n); n.Kind != yaml.MappingNode {
		p.fail(n, key, "must be a mapping")
		return nil
	}
	return pairs(n, p.file)
}

func (p *parser) vars(n *yaml.Node, key string) map[string]string {
	m := map[string]string{}
	for _, e := range p.mapping(n, key) {
		if v := deref(e.v); v.Kind != yaml.ScalarNode {
			p.fail(v, e.k.Value, "variable value must be a scalar")
		} else {
			m[e.k.Value] = v.Value
		}
	}
	return m
}

func oneOf(s string, valid ...string) bool {
	for _, v := range valid {
		if s == v {
			return true
		}
	}
	return false
}

func (p *parser) rules(n *yaml.Node, key string) []Rule {
	n = deref(n)
	if n.Kind != yaml.SequenceNode {
		p.fail(n, key, "must be a list of rules")
		return nil
	}
	var out []Rule
	for _, item := range n.Content {
		var r Rule
		for _, e := range p.mapping(item, "rules") {
			switch e.k.Value {
			case "if":
				r.If = p.str(e.v, "rules:if")
				x, err := ParseExpr(r.If)
				if err != nil {
					p.fail(e.v, "rules:if", "%v", err)
				}
				r.expr = x
			case "changes":
				r.Changes = p.list(e.v, "rules:changes")
			case "when":
				r.When = p.str(e.v, "rules:when")
				if !oneOf(r.When, "on_success", "on_failure", "always", "manual", "never") {
					p.fail(e.v, "rules:when", "invalid value %q", r.When)
				}
			default:
				p.fail(e.k, e.k.Value, "unknown keyword in rules")
			}
		}
		out = append(out, r)
	}
	return out
}

var durRe = regexp.MustCompile(`^(\d+)\s*(s|sec|seconds?|m|min|minutes?|h|hours?)$`)

// parseTimeout accepts "90m", "1h30m", "1 hour 30 minutes" style values.
func parseTimeout(s string) (time.Duration, bool) {
	var total time.Duration
	parts := strings.Fields(s)
	if len(parts) == 0 {
		return 0, false
	}
	// join "1 hour" pairs
	for i := 0; i < len(parts); i++ {
		tok := parts[i]
		if i+1 < len(parts) && !strings.ContainsAny(tok, "smh") && durRe.MatchString(tok+parts[i+1]) {
			tok += parts[i+1]
			i++
		}
		if d, err := time.ParseDuration(tok); err == nil {
			total += d
			continue
		}
		m := durRe.FindStringSubmatch(tok)
		if m == nil {
			return 0, false
		}
		var n int
		fmt.Sscan(m[1], &n)
		u := map[byte]time.Duration{'s': time.Second, 'm': time.Minute, 'h': time.Hour}[m[2][0]]
		total += time.Duration(n) * u
	}
	return total, total > 0
}

func (p *parser) job(name string, ps []kv, line int) *Job {
	j := &Job{Name: name, Line: line}
	for _, e := range ps {
		k, v := e.k.Value, e.v
		switch k {
		case "extends": // already resolved
		case "stage":
			j.Stage = p.str(v, k)
		case "image":
			j.Image = p.str(v, k)
		case "script":
			j.Script = p.list(v, k)
		case "before_script":
			j.BeforeScript, j.hasBeforeScript = p.list(v, k), true
		case "after_script":
			j.AfterScript, j.hasAfterScript = p.list(v, k), true
		case "variables":
			j.Variables = p.vars(v, k)
		case "tags":
			j.Tags = p.list(v, k)
		case "needs":
			j.Needs = p.list(v, k)
		case "rules":
			j.Rules = p.rules(v, k)
		case "when":
			j.When = p.str(v, k)
			if !oneOf(j.When, "on_success", "on_failure", "always", "manual") {
				p.fail(v, k, "invalid value %q (want on_success, on_failure, always or manual)", j.When)
			}
		case "allow_failure":
			j.AllowFailure = p.boolean(v, k)
		case "timeout":
			d, ok := parseTimeout(p.str(v, k))
			if !ok {
				p.fail(v, k, "invalid duration %q", deref(v).Value)
			}
			j.Timeout = d
		case "retry":
			j.Retry = p.integer(v, k)
			if j.Retry < 0 || j.Retry > 2 {
				p.fail(v, k, "must be 0, 1 or 2")
			}
		case "artifacts":
			for _, a := range p.mapping(v, k) {
				switch a.k.Value {
				case "paths":
					j.Artifacts.Paths = p.list(a.v, "artifacts:paths")
				case "expire_in":
					j.Artifacts.ExpireIn = p.str(a.v, "artifacts:expire_in")
				case "when":
					j.Artifacts.When = p.str(a.v, "artifacts:when")
					if !oneOf(j.Artifacts.When, "on_success", "on_failure", "always") {
						p.fail(a.v, "artifacts:when", "invalid value %q", j.Artifacts.When)
					}
				default:
					p.fail(a.k, a.k.Value, "unknown keyword in artifacts")
				}
			}
		case "cache":
			for _, a := range p.mapping(v, k) {
				switch a.k.Value {
				case "key":
					j.Cache.Key = p.str(a.v, "cache:key")
				case "paths":
					j.Cache.Paths = p.list(a.v, "cache:paths")
				default:
					p.fail(a.k, a.k.Value, "unknown keyword in cache")
				}
			}
		case "services":
			j.Services = p.list(v, k)
		case "parallel":
			j.Parallel = p.integer(v, k)
			if j.Parallel < 1 || j.Parallel > 50 {
				p.fail(v, k, "must be between 1 and 50")
			}
		case "environment":
			j.Environment = p.str(v, k)
		case "registry_push":
			j.RegistryPush = p.registryPush(v, k)
		case "executor":
			j.Executor = p.str(v, k)
			if !oneOf(j.Executor, "docker", "vm") {
				p.fail(v, k, "invalid executor %q (want docker or vm)", j.Executor)
			}
		default:
			p.fail(e.k, k, "unknown keyword")
		}
	}
	if len(j.RegistryPush) > 0 && len(j.Artifacts.Paths) == 0 {
		p.errs = append(p.errs, &Error{File: p.file, Key: "registry_push", Line: line, Msg: "registry_push needs artifacts:paths with the image tar (job " + name + ")"})
	}
	if j.Executor == "vm" && len(j.Services) > 0 {
		p.errs = append(p.errs, &Error{File: p.file, Key: "services", Line: line, Msg: "services are only supported by the docker executor (job " + name + ")"})
	}
	return j
}

// Parse parses and validates a config. The error, if any, is a joinable list of *Error.
func Parse(data []byte, includeResolver func(path string) ([]byte, error)) (*Config, error) {
	cfg, errs := parse(data, includeResolver)
	return cfg, errors.Join(errs...)
}

// Lint returns every problem found (nil when the config is valid).
func Lint(data []byte, includeResolver func(path string) ([]byte, error)) []error {
	_, errs := parse(data, includeResolver)
	return errs
}

var yamlLineRe = regexp.MustCompile(`line (\d+)`)

func yamlRoot(data []byte, file string) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		e := &Error{File: file, Msg: strings.TrimPrefix(err.Error(), "yaml: ")}
		if m := yamlLineRe.FindStringSubmatch(err.Error()); m != nil {
			fmt.Sscan(m[1], &e.Line)
		}
		return nil, e
	}
	if len(doc.Content) == 0 || deref(doc.Content[0]).Kind != yaml.MappingNode {
		return nil, &Error{File: file, Line: 1, Msg: "config must be a non-empty mapping"}
	}
	return doc.Content[0], nil
}

// safeLocal rejects absolute paths and anything escaping the repo.
func safeLocal(s string) bool {
	if s == "" || strings.HasPrefix(s, "/") || strings.Contains(s, "\\") {
		return false
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." {
			return false
		}
	}
	return path.Clean(s) != "."
}

func parse(data []byte, resolver func(string) ([]byte, error)) (*Config, []error) {
	p := &parser{}
	root, err := yamlRoot(data, "")
	if err != nil {
		return nil, []error{err}
	}
	top := pairs(root, "")
	cfg := &Config{Stages: defaultStages, Variables: map[string]string{}}

	// includes: appended below main keys, which win
	for _, e := range top {
		if e.k.Value != "include" {
			continue
		}
		for _, loc := range p.includes(e.v) {
			if !safeLocal(loc.path) {
				p.fail(loc.n, "include", "path %q must be relative and stay inside the repo", loc.path)
				continue
			}
			var b []byte
			if resolver == nil {
				err = errors.New("includes not available")
			} else {
				b, err = resolver(path.Clean(loc.path))
			}
			if err != nil {
				p.fail(loc.n, "include", "cannot read %q: %v", loc.path, err)
				continue
			}
			inc, err := yamlRoot(b, loc.path)
			if err != nil {
				p.errs = append(p.errs, err)
				continue
			}
			var add []kv
			for _, ie := range pairs(inc, loc.path) {
				if ie.k.Value == "include" {
					p.fail(ie.k, "include", "nested include is not supported")
				} else {
					add = append(add, ie)
				}
			}
			top = mergePairs(add, withoutKey(top, "include"))
		}
	}
	top = withoutKey(top, "include")

	raw := map[string]kv{}
	var order []string
	for _, e := range top {
		p.file = e.file
		k := e.k.Value
		switch k {
		case "stages":
			cfg.Stages = p.list(e.v, k)
		case "variables":
			cfg.Variables = p.vars(e.v, k)
		case "default":
			for _, d := range p.mapping(e.v, k) {
				switch d.k.Value {
				case "image":
					cfg.Default.Image = p.str(d.v, "default:image")
				case "before_script":
					cfg.Default.BeforeScript = p.list(d.v, "default:before_script")
				case "after_script":
					cfg.Default.AfterScript = p.list(d.v, "default:after_script")
				case "tags":
					cfg.Default.Tags = p.list(d.v, "default:tags")
				default:
					p.fail(d.k, d.k.Value, "unknown keyword in default")
				}
			}
		case "workflow":
			for _, w := range p.mapping(e.v, k) {
				if w.k.Value == "rules" {
					cfg.Workflow = p.rules(w.v, "workflow:rules")
				} else {
					p.fail(w.k, w.k.Value, "unknown keyword in workflow")
				}
			}
		default:
			if deref(e.v).Kind != yaml.MappingNode {
				p.fail(e.k, k, "unknown keyword (a job must be a mapping)")
				continue
			}
			raw[k] = e
			order = append(order, k)
		}
	}

	byName := map[string]*Job{}
	for _, name := range order {
		e := raw[name]
		p.file = e.file
		ps, ok := p.extend(name, raw, nil)
		if !ok {
			continue
		}
		j := p.job(name, ps, e.k.Line)
		if !strings.HasPrefix(name, ".") {
			if len(j.Script) == 0 {
				p.fail(e.k, name, "job has no script")
			}
			cfg.Jobs = append(cfg.Jobs, j)
			byName[name] = j
		}
	}
	p.file = ""

	stageIdx := map[string]int{}
	for i, s := range cfg.Stages {
		stageIdx[s] = i
	}
	for _, j := range cfg.Jobs {
		if j.Stage == "" {
			j.Stage = "test"
		}
		if _, ok := stageIdx[j.Stage]; !ok {
			p.errs = append(p.errs, &Error{Key: j.Name, Line: j.Line, Msg: fmt.Sprintf("stage %q is not in stages %v", j.Stage, cfg.Stages)})
		}
		for _, n := range j.Needs {
			d, ok := byName[n]
			switch {
			case !ok:
				p.errs = append(p.errs, &Error{Key: j.Name, Line: j.Line, Msg: fmt.Sprintf("needs unknown job %q", n)})
			case stageIdx[d.Stage] > stageIdx[j.Stage]:
				p.errs = append(p.errs, &Error{Key: j.Name, Line: j.Line, Msg: fmt.Sprintf("needs job %q from a later stage", n)})
			}
		}
	}
	for _, j := range cfg.Jobs {
		if needsCycle(j, byName, map[string]bool{}) {
			p.errs = append(p.errs, &Error{Key: j.Name, Line: j.Line, Msg: "needs cycle"})
		}
	}
	return cfg, dedupe(p.errs)
}

func needsCycle(j *Job, byName map[string]*Job, path map[string]bool) bool {
	if path[j.Name] {
		return true
	}
	path[j.Name] = true
	defer delete(path, j.Name)
	for _, n := range j.Needs {
		if d, ok := byName[n]; ok && needsCycle(d, byName, path) {
			return true
		}
	}
	return false
}

func dedupe(errs []error) []error {
	seen := map[string]bool{}
	var out []error
	for _, e := range errs {
		if !seen[e.Error()] {
			seen[e.Error()] = true
			out = append(out, e)
		}
	}
	return out
}

func withoutKey(ps []kv, key string) []kv {
	var out []kv
	for _, e := range ps {
		if e.k.Value != key {
			out = append(out, e)
		}
	}
	return out
}

type inc struct {
	path string
	n    *yaml.Node
}

// includes accepts `local: x`, a string, or a list of strings / {local: x}.
func (p *parser) includes(n *yaml.Node) []inc {
	n = deref(n)
	var out []inc
	one := func(c *yaml.Node) {
		c = deref(c)
		switch c.Kind {
		case yaml.ScalarNode:
			out = append(out, inc{c.Value, c})
		case yaml.MappingNode:
			for _, e := range pairs(c, p.file) {
				if e.k.Value == "local" {
					out = append(out, inc{p.str(e.v, "include:local"), e.v})
				} else {
					p.fail(e.k, e.k.Value, "unsupported include type (only local)")
				}
			}
		default:
			p.fail(c, "include", "invalid include")
		}
	}
	if n.Kind == yaml.SequenceNode {
		for _, c := range n.Content {
			one(c)
		}
	} else {
		one(n)
	}
	return out
}

// extend returns the job's entries with all `extends` parents merged in.
func (p *parser) extend(name string, raw map[string]kv, stack []string) ([]kv, bool) {
	for _, s := range stack {
		if s == name {
			p.fail(raw[name].k, name, "extends cycle: %s -> %s", strings.Join(stack, " -> "), name)
			return nil, false
		}
	}
	own := pairs(raw[name].v, raw[name].file)
	var base []kv
	for _, e := range own {
		if e.k.Value != "extends" {
			continue
		}
		for _, parent := range p.list(e.v, "extends") {
			if _, ok := raw[parent]; !ok {
				p.fail(e.v, "extends", "unknown job %q", parent)
				return nil, false
			}
			ps, ok := p.extend(parent, raw, append(stack, name))
			if !ok {
				return nil, false
			}
			base = mergePairs(base, ps)
		}
	}
	return mergePairs(base, own), true
}
