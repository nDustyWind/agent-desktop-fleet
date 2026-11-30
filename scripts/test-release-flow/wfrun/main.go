// Command wfrun executes the jobs of a GitHub Actions workflow on this machine, for
// scripts/test-release-flow.ps1. It reads the workflow with a YAML parser, evaluates the
// expressions and `if:` conditions the way GitHub does (for the subset the release workflow
// needs; anything else is an error), and runs every `run:` step with the shell GitHub would use
// (bash -e / bash --noprofile --norc -eo pipefail / pwsh -command ". file"), with the
// GITHUB_* variables and the GITHUB_ENV and GITHUB_OUTPUT files GitHub provides.
//
// Steps that cannot run locally are emulated, and each emulation is announced in the output:
//
//	actions/checkout          a clone of -origin at the event's commit (fetch-depth 0 or 1)
//	actions/setup-go          not run: the Go on PATH is used (its version is checked)
//	actions/upload-artifact   copies the files into <store>/artifacts/<name>
//	actions/download-artifact copies them back
//
// Any other `uses:` fails the job. -run-override replaces the text of one run step.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

type step struct {
	ID         string            `yaml:"id"`
	Name       string            `yaml:"name"`
	If         string            `yaml:"if"`
	Uses       string            `yaml:"uses"`
	Run        string            `yaml:"run"`
	Shell      string            `yaml:"shell"`
	WorkingDir string            `yaml:"working-directory"`
	With       map[string]string `yaml:"with"`
	Env        map[string]string `yaml:"env"`
}

type job struct {
	RunsOn  string            `yaml:"runs-on"`
	Needs   yaml.Node         `yaml:"needs"`
	If      string            `yaml:"if"`
	Env     map[string]string `yaml:"env"`
	Outputs map[string]string `yaml:"outputs"`
	Steps   []step            `yaml:"steps"`
}

type workflow struct {
	Env  map[string]string `yaml:"env"`
	On   map[string]any    `yaml:"on"`
	Jobs map[string]job    `yaml:"jobs"`
}

type kvList []string

func (k *kvList) String() string     { return strings.Join(*k, ",") }
func (k *kvList) Set(v string) error { *k = append(*k, v); return nil }

var (
	fWorkflow = flag.String("workflow", "", "workflow file")
	fJobs     = flag.String("jobs", "", "comma separated jobs to run (default all); needs of jobs not listed count as succeeded")
	fEvent    = flag.String("event", "push", "push or workflow_dispatch")
	fRefName  = flag.String("ref-name", "", "GITHUB_REF_NAME")
	fRefType  = flag.String("ref-type", "tag", "tag or branch")
	fSHA      = flag.String("sha", "", "GITHUB_SHA")
	fRepo     = flag.String("github-repo", "", "GITHUB_REPOSITORY")
	fOrigin   = flag.String("origin", "", "bare repository that actions/checkout clones")
	fWork     = flag.String("work", "", "directory for the runner workspaces")
	fStore    = flag.String("store", "", "fake GitHub store (artifacts live here)")
	fShim     = flag.String("shim-dir", "", "directory put first on PATH")
	fBash     = flag.String("bash", "bash", "bash executable for bash steps")
	fResult   = flag.String("result", "", "write the job results as JSON here")
	inputs    kvList
	overrides kvList
)

func init() {
	flag.Var(&inputs, "input", "workflow_dispatch input name=value (repeatable)")
	flag.Var(&overrides, "run-override", "prefix=>file: replace a run step starting with prefix by the file's text (repeatable)")
}

func internal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "wfrun: "+format+"\n", a...)
	os.Exit(3)
}

// ---------------------------------------------------------------- expressions

type val struct {
	kind int // 0 null, 1 bool, 2 string
	b    bool
	s    string
}

func vBool(b bool) val  { return val{kind: 1, b: b} }
func vStr(s string) val { return val{kind: 2, s: s} }
func (v val) truthy() bool {
	switch v.kind {
	case 1:
		return v.b
	case 2:
		return v.s != ""
	}
	return false
}
func (v val) str() string {
	switch v.kind {
	case 1:
		if v.b {
			return "true"
		}
		return "false"
	case 2:
		return v.s
	}
	return ""
}

type jobState struct {
	result  string // success failure skipped
	outputs map[string]string
}

type stepState struct {
	outputs map[string]string
	outcome string
}

type evalCtx struct {
	github    map[string]string
	env       map[string]string
	inputs    map[string]val
	steps     map[string]*stepState
	needs     map[string]*jobState
	runnerOS  string
	failed    bool // a previous step of this job failed
	hasStatus bool
}

func (c *evalCtx) lookup(p []string) (val, error) {
	bad := func() (val, error) {
		return val{}, fmt.Errorf("context %q is not available here", strings.Join(p, "."))
	}
	switch p[0] {
	case "github":
		if len(p) == 2 {
			if v, ok := c.github[p[1]]; ok {
				return vStr(v), nil
			}
		}
	case "env":
		if len(p) == 2 {
			if v, ok := c.env[p[1]]; ok {
				return vStr(v), nil
			}
			return val{}, nil
		}
	case "inputs":
		if len(p) == 2 {
			if v, ok := c.inputs[p[1]]; ok {
				return v, nil
			}
		}
	case "runner":
		if len(p) == 2 && p[1] == "os" {
			return vStr(c.runnerOS), nil
		}
	case "steps":
		if len(p) == 4 && p[2] == "outputs" {
			st := c.steps[p[1]]
			if st == nil {
				return val{}, fmt.Errorf("%s: step %q has not run", strings.Join(p, "."), p[1])
			}
			if v, ok := st.outputs[p[3]]; ok {
				return vStr(v), nil
			}
			return val{}, fmt.Errorf("%s: step %q did not set output %q", strings.Join(p, "."), p[1], p[3])
		}
	case "needs":
		if len(p) == 4 && p[2] == "outputs" {
			j := c.needs[p[1]]
			if j == nil {
				return val{}, fmt.Errorf("%s: job %q is not in the run", strings.Join(p, "."), p[1])
			}
			if v, ok := j.outputs[p[3]]; ok {
				return vStr(v), nil
			}
			return val{}, fmt.Errorf("%s: job %q has no output %q", strings.Join(p, "."), p[1], p[3])
		}
	}
	return bad()
}

type parser struct {
	s   string
	i   int
	c   *evalCtx
	err error
}

func (p *parser) ws() {
	for p.i < len(p.s) && (p.s[p.i] == ' ' || p.s[p.i] == '\t' || p.s[p.i] == '\n') {
		p.i++
	}
}
func (p *parser) peek(t string) bool { p.ws(); return strings.HasPrefix(p.s[p.i:], t) }
func (p *parser) eat(t string) bool {
	if p.peek(t) {
		p.i += len(t)
		return true
	}
	return false
}
func (p *parser) fail(f string, a ...any) val {
	if p.err == nil {
		p.err = fmt.Errorf(f, a...)
	}
	return val{}
}

func (p *parser) or(ev bool) val {
	l := p.and(ev)
	for p.eat("||") {
		r := p.and(ev && !l.truthy())
		if !l.truthy() {
			l = r
		}
	}
	return l
}
func (p *parser) and(ev bool) val {
	l := p.eq(ev)
	for p.eat("&&") {
		r := p.eq(ev && l.truthy())
		if l.truthy() {
			l = r
		}
	}
	return l
}
func (p *parser) eq(ev bool) val {
	l := p.unary(ev)
	for {
		switch {
		case p.eat("=="):
			r := p.unary(ev)
			l = vBool(strings.EqualFold(l.str(), r.str()))
		case p.eat("!="):
			r := p.unary(ev)
			l = vBool(!strings.EqualFold(l.str(), r.str()))
		default:
			return l
		}
	}
}
func (p *parser) unary(ev bool) val {
	if p.peek("!") && !p.peek("!=") {
		p.eat("!")
		return vBool(!p.unary(ev).truthy())
	}
	return p.primary(ev)
}

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*(\.[A-Za-z0-9_-]+)*`)

func (p *parser) primary(ev bool) val {
	p.ws()
	if p.i >= len(p.s) {
		return p.fail("unexpected end of expression %q", p.s)
	}
	if p.eat("(") {
		v := p.or(ev)
		if !p.eat(")") {
			return p.fail("missing ) in %q", p.s)
		}
		return v
	}
	if p.s[p.i] == '\'' {
		p.i++
		var b strings.Builder
		for p.i < len(p.s) {
			if p.s[p.i] == '\'' {
				if p.i+1 < len(p.s) && p.s[p.i+1] == '\'' {
					b.WriteByte('\'')
					p.i += 2
					continue
				}
				p.i++
				return vStr(b.String())
			}
			b.WriteByte(p.s[p.i])
			p.i++
		}
		return p.fail("unterminated string in %q", p.s)
	}
	m := identRe.FindString(p.s[p.i:])
	if m == "" {
		return p.fail("cannot parse %q at %q", p.s, p.s[p.i:])
	}
	p.i += len(m)
	switch m {
	case "true":
		return vBool(true)
	case "false":
		return vBool(false)
	case "null":
		return val{}
	}
	if p.peek("(") {
		p.eat("(")
		if !p.eat(")") {
			return p.fail("function %s takes no arguments here", m)
		}
		p.c.hasStatus = true
		switch m {
		case "success":
			return vBool(!p.c.failed)
		case "always":
			return vBool(true)
		case "failure":
			return vBool(p.c.failed)
		case "cancelled":
			return vBool(false)
		}
		return p.fail("unsupported function %s()", m)
	}
	if !ev {
		return val{}
	}
	v, err := p.c.lookup(strings.Split(m, "."))
	if err != nil && p.err == nil {
		p.err = err
	}
	return v
}

func (c *evalCtx) eval(expr string) (val, error) {
	p := &parser{s: expr, c: c}
	v := p.or(true)
	p.ws()
	if p.err == nil && p.i != len(p.s) {
		p.err = fmt.Errorf("trailing text %q in expression %q", p.s[p.i:], expr)
	}
	return v, p.err
}

var interpRe = regexp.MustCompile(`\$\{\{(.*?)\}\}`)

func (c *evalCtx) interp(s string) (string, error) {
	var firstErr error
	out := interpRe.ReplaceAllStringFunc(s, func(m string) string {
		v, err := c.eval(strings.TrimSpace(m[3 : len(m)-2]))
		if err != nil && firstErr == nil {
			firstErr = err
		}
		return v.str()
	})
	return out, firstErr
}

// cond evaluates an `if:` field; an empty one is success().
func (c *evalCtx) cond(s string) (bool, error) {
	if strings.TrimSpace(s) == "" {
		return !c.failed, nil
	}
	e := strings.TrimSpace(s)
	if strings.HasPrefix(e, "${{") && strings.HasSuffix(e, "}}") {
		e = strings.TrimSpace(e[3 : len(e)-2])
	}
	c.hasStatus = false
	v, err := c.eval(e)
	if err != nil {
		return false, err
	}
	if !c.hasStatus && c.failed { // GitHub adds an implicit success()
		return false, nil
	}
	return v.truthy(), nil
}

// ---------------------------------------------------------------- run

var (
	wf workflow
)

type stepResult struct {
	Name    string `json:"name"`
	Outcome string `json:"outcome"`
	Note    string `json:"note,omitempty"`
}
type jobResult struct {
	Result  string            `json:"result"`
	Outputs map[string]string `json:"outputs"`
	Steps   []stepResult      `json:"steps"`
}

func needsOf(j job) []string {
	var n []string
	switch j.Needs.Kind {
	case yaml.ScalarNode:
		n = []string{j.Needs.Value}
	case yaml.SequenceNode:
		for _, c := range j.Needs.Content {
			n = append(n, c.Value)
		}
	}
	return n
}

func main() {
	flag.Parse()
	for _, f := range []*string{fWorkflow, fRefName, fSHA, fRepo, fOrigin, fWork, fStore, fShim} {
		if *f == "" {
			internal("missing required flags (-workflow -ref-name -sha -github-repo -origin -work -store -shim-dir)")
		}
	}
	raw, err := os.ReadFile(*fWorkflow)
	if err != nil {
		internal("%v", err)
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		internal("parsing %s: %v", *fWorkflow, err)
	}
	checkTrigger(raw)

	selected := map[string]bool{}
	if *fJobs != "" {
		for _, n := range strings.Split(*fJobs, ",") {
			if _, ok := wf.Jobs[n]; !ok {
				internal("no job %q in the workflow", n)
			}
			selected[n] = true
		}
	} else {
		for n := range wf.Jobs {
			selected[n] = true
		}
	}
	// order: repeatedly take selected jobs whose selected needs are done
	var order []string
	done := map[string]bool{}
	for len(order) < len(selected) {
		progress := false
		var names []string
		for n := range selected {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			if done[n] {
				continue
			}
			ok := true
			for _, d := range needsOf(wf.Jobs[n]) {
				if selected[d] && !done[d] {
					ok = false
				}
			}
			if ok {
				order = append(order, n)
				done[n] = true
				progress = true
			}
		}
		if !progress {
			internal("cyclic needs")
		}
	}

	gh := map[string]string{
		"event_name": *fEvent, "ref_name": *fRefName, "sha": *fSHA, "repository": *fRepo,
		"ref_type": *fRefType, "token": "dummy-github-token-not-real",
	}
	if *fRefType == "tag" {
		gh["ref"] = "refs/tags/" + *fRefName
	} else {
		gh["ref"] = "refs/heads/" + *fRefName
	}
	base := &evalCtx{github: gh, inputs: dispatchInputs(), steps: map[string]*stepState{}, needs: map[string]*jobState{}}
	wfEnv := map[string]string{}
	for k, v := range wf.Env {
		s, err := base.interp(v)
		if err != nil {
			internal("workflow env %s: %v", k, err)
		}
		wfEnv[k] = s
	}

	results := map[string]*jobResult{}
	states := map[string]*jobState{}
	for _, name := range order {
		j := wf.Jobs[name]
		fmt.Printf("\n==== job %s (runs-on %s)\n", name, j.RunsOn)
		jr := &jobResult{Outputs: map[string]string{}}
		results[name] = jr
		ctx := &evalCtx{github: gh, env: wfEnv, inputs: base.inputs, steps: map[string]*stepState{}, needs: map[string]*jobState{}, runnerOS: runnerOS(j)}
		needsOK := true
		for _, d := range needsOf(j) {
			if st, ok := states[d]; ok {
				ctx.needs[d] = st
				if st.result != "success" {
					needsOK = false
				}
			}
		}
		ctx.failed = !needsOK
		run, err := ctx.cond(j.If)
		if err != nil {
			internal("job %s if: %v", name, err)
		}
		if !run {
			fmt.Printf("---- job %s skipped (needs ok: %v, if: %q)\n", name, needsOK, j.If)
			jr.Result = "skipped"
			states[name] = &jobState{result: "skipped", outputs: map[string]string{}}
			continue
		}
		ctx.failed = false
		runJob(name, j, ctx, wfEnv, jr)
		out := map[string]string{}
		for k, v := range j.Outputs {
			s, err := ctx.interp(v)
			if err != nil {
				fmt.Printf("job %s output %s: %v\n", name, k, err)
				jr.Result = "failure"
			}
			out[k] = s
		}
		jr.Outputs = out
		states[name] = &jobState{result: jr.Result, outputs: out}
		fmt.Printf("---- job %s: %s\n", name, jr.Result)
	}
	if *fResult != "" {
		b, _ := json.MarshalIndent(map[string]any{"jobs": results}, "", "  ")
		if err := os.WriteFile(*fResult, b, 0o644); err != nil {
			internal("%v", err)
		}
	}
	for _, n := range order {
		fmt.Printf("RESULT job %s %s\n", n, results[n].Result)
	}
}

func runnerOS(j job) string {
	if strings.HasPrefix(j.RunsOn, "windows") {
		return "Windows"
	}
	return "Linux"
}

func checkTrigger(raw []byte) {
	switch *fEvent {
	case "push":
		push, ok := wf.On["push"].(map[string]any)
		if !ok {
			internal("the workflow has no push trigger")
		}
		tags, _ := push["tags"].([]any)
		if *fRefType != "tag" || len(tags) == 0 {
			internal("the push trigger only fires for tags")
		}
		for _, t := range tags {
			if ok, _ := path.Match(fmt.Sprint(t), *fRefName); ok {
				return
			}
		}
		internal("tag %s matches none of the push tag filters %v: the workflow would not start", *fRefName, tags)
	case "workflow_dispatch":
		if _, ok := wf.On["workflow_dispatch"]; !ok {
			internal("the workflow has no workflow_dispatch trigger")
		}
	default:
		internal("unsupported event %q", *fEvent)
	}
}

func dispatchInputs() map[string]val {
	in := map[string]val{}
	decl := map[string]map[string]any{}
	if wd, ok := wf.On["workflow_dispatch"].(map[string]any); ok {
		if m, ok := wd["inputs"].(map[string]any); ok {
			for k, v := range m {
				if mm, ok := v.(map[string]any); ok {
					decl[k] = mm
				}
			}
		}
	}
	given := map[string]string{}
	for _, kv := range inputs {
		k, v, _ := strings.Cut(kv, "=")
		if _, ok := decl[k]; !ok {
			internal("input %q is not declared by workflow_dispatch", k)
		}
		given[k] = v
	}
	for k, d := range decl {
		if *fEvent != "workflow_dispatch" {
			in[k] = val{}
			continue
		}
		s, ok := given[k]
		if !ok {
			if dv, has := d["default"]; has {
				s = fmt.Sprint(dv)
			} else {
				internal("input %q has no default and was not given", k)
			}
		}
		if d["type"] == "boolean" {
			if s != "true" && s != "false" {
				internal("boolean input %q must be true or false, got %q", k, s)
			}
			in[k] = vBool(s == "true")
		} else {
			in[k] = vStr(s)
		}
	}
	return in
}

type jobEnv struct {
	dir, ws, tmp string
	fileEnv      map[string]string // from GITHUB_ENV
	declared     map[string]string // workflow + job env
}

func runJob(name string, j job, ctx *evalCtx, wfEnv map[string]string, jr *jobResult) {
	dir := filepath.Join(*fWork, name)
	os.RemoveAll(dir)
	je := &jobEnv{dir: dir, ws: filepath.Join(dir, "ws"), tmp: filepath.Join(dir, "tmp"), fileEnv: map[string]string{}, declared: map[string]string{}}
	for _, d := range []string{je.ws, je.tmp} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			internal("%v", err)
		}
	}
	for k, v := range wfEnv {
		je.declared[k] = v
	}
	for k, v := range j.Env {
		s, err := ctx.interp(v)
		if err != nil {
			internal("job env %s: %v", k, err)
		}
		je.declared[k] = s
	}
	ctx.env = je.declared
	jr.Result = "success"
	for i, st := range j.Steps {
		label := st.Name
		if label == "" {
			label = st.Uses
		}
		if label == "" {
			label = fmt.Sprintf("step %d", i+1)
		}
		ok, err := ctx.cond(st.If)
		if err != nil {
			fmt.Printf("---- step %q: cannot evaluate if: %v\n", label, err)
			jr.Steps = append(jr.Steps, stepResult{Name: label, Outcome: "failure", Note: err.Error()})
			jr.Result, ctx.failed = "failure", true
			continue
		}
		if !ok {
			fmt.Printf("---- step %q skipped (if %q)\n", label, st.If)
			jr.Steps = append(jr.Steps, stepResult{Name: label, Outcome: "skipped"})
			continue
		}
		fmt.Printf("---- step %q\n", label)
		ss := &stepState{outputs: map[string]string{}}
		note, err := runStep(j, st, ctx, je, ss)
		if st.ID != "" {
			ctx.steps[st.ID] = ss
		}
		sr := stepResult{Name: label, Outcome: "success", Note: note}
		if err != nil {
			fmt.Printf("---- step %q FAILED: %v\n", label, err)
			sr.Outcome, sr.Note = "failure", err.Error()
			jr.Result, ctx.failed = "failure", true
		}
		jr.Steps = append(jr.Steps, sr)
	}
}

func baseEnv() []string {
	var out []string
	for _, e := range os.Environ() {
		k, _, _ := strings.Cut(e, "=")
		u := strings.ToUpper(k)
		if u == "GH_TOKEN" || u == "GITHUB_TOKEN" || strings.HasPrefix(u, "GITHUB_") || strings.HasPrefix(u, "RUNNER_") || u == "CI" || u == "PATH" || strings.HasPrefix(u, "FAKE_GH_") {
			continue
		}
		out = append(out, e)
	}
	return out
}

func stepEnv(j job, st step, ctx *evalCtx, je *jobEnv, envFile, outFile string) ([]string, error) {
	e := baseEnv()
	set := func(k, v string) { e = append(e, k+"="+v) }
	pathSep := string(os.PathListSeparator)
	set("PATH", *fShim+pathSep+os.Getenv("PATH"))
	set("CI", "true")
	set("GITHUB_ACTIONS", "true")
	set("GITHUB_REF_NAME", ctx.github["ref_name"])
	set("GITHUB_REF", ctx.github["ref"])
	set("GITHUB_REF_TYPE", ctx.github["ref_type"])
	set("GITHUB_SHA", ctx.github["sha"])
	set("GITHUB_REPOSITORY", ctx.github["repository"])
	set("GITHUB_EVENT_NAME", ctx.github["event_name"])
	set("GITHUB_WORKSPACE", je.ws)
	set("GITHUB_ENV", filepath.ToSlash(envFile))
	set("GITHUB_OUTPUT", filepath.ToSlash(outFile))
	set("RUNNER_OS", ctx.runnerOS)
	set("RUNNER_TEMP", je.tmp)
	set("GIT_CONFIG_NOSYSTEM", "1")
	set("GIT_CONFIG_GLOBAL", filepath.Join(*fWork, "empty.gitconfig"))
	// the fake gh's configuration: the runner has it, a workflow cannot rely on it
	set("FAKE_GH_STORE", *fStore)
	set("FAKE_GH_REPO", *fRepo)
	set("FAKE_GH_ORIGIN", *fOrigin)
	merged := map[string]string{}
	for k, v := range je.declared {
		merged[k] = v
	}
	for k, v := range je.fileEnv {
		merged[k] = v
	}
	for k, v := range st.Env {
		s, err := ctx.interp(v)
		if err != nil {
			return nil, fmt.Errorf("env %s: %v", k, err)
		}
		merged[k] = s
	}
	for k, v := range merged {
		set(k, v)
	}
	return e, nil
}

func runStep(j job, st step, ctx *evalCtx, je *jobEnv, ss *stepState) (string, error) {
	os.WriteFile(filepath.Join(*fWork, "empty.gitconfig"), nil, 0o644)
	envFile := filepath.Join(je.tmp, fmt.Sprintf("env-%d", len(ctx.steps)+int(nextSeq())))
	outFile := envFile + "-out"
	for _, f := range []string{envFile, outFile} {
		os.WriteFile(f, nil, 0o644)
	}
	env, err := stepEnv(j, st, ctx, je, envFile, outFile)
	if err != nil {
		return "", err
	}
	var note string
	if st.Uses != "" {
		note, err = runUses(st, ctx, je, env)
	} else {
		note, err = runShell(j, st, ctx, je, env)
	}
	// the command files are read even after a failure, like the runner does
	if perr := readCommandFile(envFile, func(k, v string) { je.fileEnv[k] = v }); perr != nil && err == nil {
		err = perr
	}
	if perr := readCommandFile(outFile, func(k, v string) { ss.outputs[k] = v }); perr != nil && err == nil {
		err = perr
	}
	return note, err
}

var seq int

func nextSeq() int { seq++; return seq }

func readCommandFile(file string, set func(k, v string)) error {
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		return fmt.Errorf("%s starts with a UTF-8 BOM, which breaks the first variable on a real runner", filepath.Base(file))
	}
	lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		if l == "" {
			continue
		}
		if k, d, ok := strings.Cut(l, "<<"); ok && !strings.Contains(k, "=") {
			var body []string
			i++
			for ; i < len(lines) && lines[i] != d; i++ {
				body = append(body, lines[i])
			}
			set(k, strings.Join(body, "\n"))
			continue
		}
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			return fmt.Errorf("%s: malformed line %q", filepath.Base(file), l)
		}
		set(k, v)
	}
	return nil
}

type prefixWriter struct {
	w      io.Writer
	prefix string
	mid    bool
}

func (p *prefixWriter) Write(b []byte) (int, error) {
	for _, line := range strings.SplitAfter(string(b), "\n") {
		if line == "" {
			continue
		}
		if !p.mid {
			io.WriteString(p.w, p.prefix)
		}
		io.WriteString(p.w, line)
		p.mid = !strings.HasSuffix(line, "\n")
	}
	return len(b), nil
}

func shellFor(j job, st step) string {
	if st.Shell != "" {
		return st.Shell
	}
	if runnerOS(j) == "Windows" {
		return "pwsh"
	}
	return "bash"
}

func runShell(j job, st step, ctx *evalCtx, je *jobEnv, env []string) (string, error) {
	text := st.Run
	note := ""
	trim := strings.TrimSpace(text)
	for _, o := range overrides {
		pre, file, ok := strings.Cut(o, "=>")
		if ok && strings.HasPrefix(trim, pre) {
			b, err := os.ReadFile(file)
			if err != nil {
				return "", err
			}
			text = string(b)
			note = "LOCAL SUBSTITUTE for: " + strings.SplitN(trim, "\n", 2)[0]
			fmt.Println("   (" + note + ")")
		}
	}
	text, err := ctx.interp(text)
	if err != nil {
		return note, err
	}
	sh := shellFor(j, st)
	var cmd *exec.Cmd
	var script string
	seqn := nextSeq()
	switch sh {
	case "bash":
		script = filepath.Join(je.tmp, fmt.Sprintf("step%d.sh", seqn))
		if err := os.WriteFile(script, []byte(text), 0o755); err != nil {
			return note, err
		}
		args := []string{"-e", filepath.ToSlash(script)}
		if st.Shell == "bash" { // explicit shell: bash is run with pipefail
			args = []string{"--noprofile", "--norc", "-eo", "pipefail", filepath.ToSlash(script)}
		}
		cmd = exec.Command(*fBash, args...)
	case "pwsh":
		script = filepath.Join(je.tmp, fmt.Sprintf("step%d.ps1", seqn))
		body := "$ErrorActionPreference = 'stop'\n" + text + "\nif ((Test-Path -LiteralPath variable:\\LASTEXITCODE)) { exit $LASTEXITCODE }"
		if err := os.WriteFile(script, []byte(body), 0o644); err != nil {
			return note, err
		}
		cmd = exec.Command("pwsh", "-NoLogo", "-NonInteractive", "-command", ". '"+script+"'")
	default:
		return note, fmt.Errorf("unsupported shell %q", sh)
	}
	cmd.Dir = je.ws
	if st.WorkingDir != "" {
		cmd.Dir = filepath.Join(je.ws, st.WorkingDir)
	}
	cmd.Env = env
	pw := &prefixWriter{w: os.Stdout, prefix: "     | "}
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Run(); err != nil {
		return note, fmt.Errorf("%s exited with %v", sh, err)
	}
	return note, nil
}

func git(dir string, env []string, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = env
	pw := &prefixWriter{w: os.Stdout, prefix: "     | "}
	cmd.Stdout, cmd.Stderr = pw, pw
	return cmd.Run()
}

func runUses(st step, ctx *evalCtx, je *jobEnv, env []string) (string, error) {
	action, ver, _ := strings.Cut(st.Uses, "@")
	if ver == "" {
		return "", fmt.Errorf("%s is not pinned to a version", action)
	}
	with := map[string]string{}
	for k, v := range st.With {
		s, err := ctx.interp(v)
		if err != nil {
			return "", err
		}
		with[k] = s
	}
	note := "EMULATED " + st.Uses
	fmt.Println("   (" + note + ")")
	switch action {
	case "actions/checkout":
		url := "file:///" + filepath.ToSlash(*fOrigin)
		sha := ctx.github["sha"]
		steps := [][]string{{"init", "-q"}, {"remote", "add", "origin", url}}
		if with["fetch-depth"] == "0" {
			steps = append(steps,
				[]string{"fetch", "-q", "origin", "+refs/heads/*:refs/remotes/origin/*", "+refs/tags/*:refs/tags/*"},
				[]string{"checkout", "-q", "--detach", sha})
		} else {
			steps = append(steps,
				[]string{"fetch", "-q", "--depth=1", "origin", sha},
				[]string{"checkout", "-q", "--detach", "FETCH_HEAD"})
		}
		for _, a := range steps {
			if err := git(je.ws, env, a...); err != nil {
				return note, fmt.Errorf("git %s: %v", strings.Join(a, " "), err)
			}
		}
		return note, nil
	case "actions/setup-go":
		gv := with["go-version-file"]
		if gv == "" {
			return note, fmt.Errorf("setup-go: only go-version-file is supported here")
		}
		b, err := os.ReadFile(filepath.Join(je.ws, gv))
		if err != nil {
			return note, err
		}
		m := regexp.MustCompile(`(?m)^go (\d+\.\d+(\.\d+)?)`).FindStringSubmatch(string(b))
		if m == nil {
			return note, fmt.Errorf("no go directive in %s", gv)
		}
		fmt.Printf("     | setup-go not run: %s wants Go %s, local toolchain is %s\n", gv, m[1], runtime.Version())
		return note + " (installed Go used)", nil
	case "actions/upload-artifact":
		return note, uploadArtifact(with, je)
	case "actions/download-artifact":
		return note, downloadArtifact(with, je)
	}
	return note, fmt.Errorf("unsupported action %s: add an emulation or run it on GitHub", st.Uses)
}

func uploadArtifact(with map[string]string, je *jobEnv) error {
	name := with["name"]
	if name == "" {
		return fmt.Errorf("upload-artifact: name is required here")
	}
	dst := filepath.Join(*fStore, "artifacts", name)
	if _, err := os.Stat(dst); err == nil {
		return fmt.Errorf("upload-artifact: an artifact named %s already exists in this run (v4+ refuses duplicates)", name)
	}
	var files []string
	var roots []string
	for _, pat := range strings.Split(with["path"], "\n") {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		m, err := filepath.Glob(filepath.Join(je.ws, filepath.FromSlash(pat)))
		if err != nil {
			return err
		}
		for _, f := range m {
			if st, err := os.Stat(f); err == nil && st.IsDir() {
				filepath.WalkDir(f, func(p string, d os.DirEntry, err error) error {
					if err == nil && !d.IsDir() {
						files = append(files, p)
					}
					return nil
				})
				roots = append(roots, f)
			} else {
				files = append(files, f)
				roots = append(roots, filepath.Dir(f))
			}
		}
	}
	if len(files) == 0 {
		if with["if-no-files-found"] == "error" {
			return fmt.Errorf("upload-artifact: no files found for path %q", with["path"])
		}
		return nil
	}
	// like the real action: paths are stored relative to the least common ancestor of the roots
	lca := roots[0]
	for _, r := range roots[1:] {
		for !strings.HasPrefix(r+string(os.PathSeparator), lca+string(os.PathSeparator)) {
			lca = filepath.Dir(lca)
		}
	}
	for _, f := range files {
		rel, _ := filepath.Rel(lca, f)
		if err := copyFile(f, filepath.Join(dst, rel)); err != nil {
			return err
		}
	}
	fmt.Printf("     | artifact %s: %d file(s)\n", name, len(files))
	return nil
}

func downloadArtifact(with map[string]string, je *jobEnv) error {
	name := with["name"]
	src := filepath.Join(*fStore, "artifacts", name)
	if name == "" {
		return fmt.Errorf("download-artifact: name is required here")
	}
	if _, err := os.Stat(src); err != nil {
		return fmt.Errorf("download-artifact: artifact %q not found", name)
	}
	dst := filepath.Join(je.ws, filepath.FromSlash(with["path"]))
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		return copyFile(p, filepath.Join(dst, rel))
	})
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(out)
	if _, err := io.Copy(w, in); err != nil {
		out.Close()
		return err
	}
	if err := w.Flush(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
