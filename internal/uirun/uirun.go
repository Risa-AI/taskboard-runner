// Package uirun runs a ui job: the suite's Playwright specs, against the
// environment's frontend, with the Playwright the runner's UI image
// installs. It knows nothing of taskboard: the fleet hands it a job, the
// environment's secrets and a redactor, and is told each test as it ends,
// masked, and which files a failure left.
package uirun

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Risa-AI/taskboard-runner/pkg/apitest"
	"github.com/Risa-AI/taskboard-runner/pkg/protocol"
	"github.com/Risa-AI/taskboard-runner/pkg/uispec"
)

//go:embed reporter.cjs
var reporter []byte

const (
	// DefaultModules is where the UI image installs @playwright/test.
	DefaultModules = "/opt/tb-ui/node_modules"
	// MaxReason is how much of a failed test's error is kept.
	MaxReason = 2 << 10
	// MaxSnapshot is how much of a failed test's page snapshot is kept.
	MaxSnapshot = 16 << 10
	// TestTimeout bounds one test; the job's timeout bounds the run.
	TestTimeout = 60 * time.Second

	reporterFile = "tb-reporter.cjs"
	configFile   = "playwright.config.ts"
)

// Options says where Playwright is and how a run is stopped. The zero value
// is the UI image's.
type Options struct {
	// Command starts Playwright in the run's directory. The default is
	// npx --no playwright test: --no, so npx never downloads a Playwright
	// the image does not have.
	Command []string
	// Modules is the node_modules holding @playwright/test, linked into
	// each run's directory.
	Modules string
	// KillAfter is how long Playwright has to stop after SIGTERM before it
	// is killed (10 s).
	KillAfter time.Duration
	// Version asks Playwright its version, beside Modules; the default is
	// npx --no -- playwright --version (without the --, npx answers
	// --version itself, with npm's).
	Version []string
}

func (o Options) withDefaults() Options {
	if len(o.Command) == 0 {
		o.Command = []string{"npx", "--no", "playwright", "test"}
	}
	if o.Modules == "" {
		o.Modules = DefaultModules
	}
	if o.KillAfter == 0 {
		o.KillAfter = 10 * time.Second
	}
	if len(o.Version) == 0 {
		o.Version = []string{"npx", "--no", "--", "playwright", "--version"}
	}
	return o
}

// Available asks the installed Playwright its version, and says whether it
// answered: the runner reports the ui capability only when it can run a ui
// job. A runner without Modules (the API image) is not asked.
func Available(ctx context.Context, opt Options) (string, bool) {
	opt = opt.withDefaults()
	if fi, err := os.Stat(opt.Modules); err != nil || !fi.IsDir() {
		return "", false
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, opt.Version[0], opt.Version[1:]...)
	cmd.Dir = filepath.Dir(opt.Modules)
	for _, n := range passed {
		if v, ok := os.LookupEnv(n); ok {
			cmd.Env = append(cmd.Env, n+"="+v)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	// Playwright answers "Version 1.63.0"; anything else is not Playwright.
	v, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "Version ")
	return v, ok && v != ""
}

// Artifact is a file a failed test left, kept for upload.
type Artifact struct {
	Index       int
	Kind        string
	Path        string
	ContentType string
	Size        int64
}

// Test is one finished test: the case to post, masked and cut, and the
// files kept for it within the caps.
type Test struct {
	Case      protocol.CaseResult
	Artifacts []Artifact
}

// Report is what a run of Playwright left.
type Report struct {
	// Total is how many tests the suite has, setup tests included; one never
	// reached is not run.
	Total int
	Tests []Test
	// Problem says why Playwright failed outside any test -- a spec that
	// does not compile, a bad import, an exit with no failed test -- masked.
	// Empty when it did not.
	Problem string
}

// passed is all a spec gets of the runner's own environment: enough to
// start node and find the browsers. The fleet token, and anything else the
// runner was started with, never reaches it.
var passed = []string{"PATH", "HOME", "TMPDIR", "PLAYWRIGHT_BROWSERS_PATH"}

// reserved are names the runner sets, which a variable or a secret may not
// replace.
var reserved = append([]string{"BASE_URL", "API_URL", "CI", "NODE_OPTIONS"}, passed...)

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Run checks the job, lays it out in dir, and runs Playwright there until it
// ends or ctx does. onTest is called for each test as it ends, in order. An
// error means nothing ran: it says why, and may name a secret but never
// holds a value.
func Run(ctx context.Context, dir string, job protocol.Job, secrets map[string]string, red *apitest.Redactor, opt Options, onTest func(Test)) (Report, error) {
	opt = opt.withDefaults()
	ui, err := settings(job)
	if err != nil {
		return Report{}, err
	}
	if err := checkFiles(job.Suite.Files); err != nil {
		return Report{}, err
	}
	if !hasSpec(job.Suite.Files) {
		return Report{}, errors.New("the suite has no .spec.ts file, so there is no test to run")
	}
	env, err := environ(job, secrets)
	if err != nil {
		return Report{}, err
	}
	if err := installed(opt.Modules); err != nil {
		return Report{}, err
	}
	if err := layOut(dir, job.Suite.Files, config(ui), opt.Modules); err != nil {
		return Report{}, err
	}
	budget := int64(protocol.MaxRunArtifactBytes)
	return play(ctx, dir, env, red, opt, onTest, func(index int, l line) (Test, bool) {
		return testOf(index, l, dir, red, &budget), true
	})
}

// checkFiles refuses a suite that breaks a file rule, naming the first
// three problems.
func checkFiles(files []protocol.File) error {
	problems := uispec.Check(files)
	if len(problems) == 0 {
		return nil
	}
	lines := make([]string, 0, 3)
	for i, p := range problems {
		if i == 3 {
			break
		}
		lines = append(lines, p.String())
	}
	return fmt.Errorf("the suite has %d problem(s): %s", len(problems), strings.Join(lines, "; "))
}

// installed refuses a runner without Playwright: the API image.
func installed(modules string) error {
	if fi, err := os.Stat(modules); err != nil || !fi.IsDir() {
		return fmt.Errorf("Playwright is not installed here (%s is missing): run the runner's UI image, ghcr.io/risa-ai/taskboard-runner:<version>-ui", modules)
	}
	return nil
}

// settings reads the job's UI part.
func settings(job protocol.Job) (protocol.JobUI, error) {
	if job.UI == nil {
		return protocol.JobUI{}, errors.New("the job has no UI settings")
	}
	ui := *job.UI
	u, err := url.Parse(ui.URL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ui, errors.New("the environment's UI URL is not an http(s) address")
	}
	switch ui.Artifacts {
	case "":
		ui.Artifacts = protocol.ArtifactsOnFailure
	case protocol.ArtifactsOnFailure, protocol.ArtifactsOff:
	default:
		return ui, fmt.Errorf("artifacts %q is neither %q nor %q", ui.Artifacts, protocol.ArtifactsOnFailure, protocol.ArtifactsOff)
	}
	return ui, nil
}

func hasSpec(files []protocol.File) bool {
	for _, f := range files {
		if uispec.IsSpec(f.Name) {
			return true
		}
	}
	return false
}

// environ is the whole environment Playwright runs with: what passed lets
// through, BASE_URL (the frontend), API_URL (the API, for making test
// data), CI, and each variable and secret of the environment under its own
// name.
func environ(job protocol.Job, secrets map[string]string) ([]string, error) {
	taken := map[string]string{}
	for _, n := range reserved {
		taken[n] = "the runner's own"
	}
	add := func(kind string, values map[string]string) error {
		for _, n := range sortedKeys(values) {
			switch {
			case !envName.MatchString(n):
				return fmt.Errorf("%s %q is not a name a spec can read as process.env.%s; rename it", kind, n, n)
			case taken[n] != "":
				return fmt.Errorf("%s %s would replace %s %s; rename it", kind, n, taken[n], n)
			}
			taken[n] = kind
		}
		return nil
	}
	if err := add("variable", job.Environment.Variables); err != nil {
		return nil, err
	}
	if err := add("secret", secrets); err != nil {
		return nil, err
	}
	var env []string
	for _, n := range passed {
		if v, ok := os.LookupEnv(n); ok {
			env = append(env, n+"="+v)
		}
	}
	env = append(env, "BASE_URL="+job.UI.URL, "API_URL="+job.Environment.BaseURL, "CI=1")
	for _, n := range sortedKeys(job.Environment.Variables) {
		env = append(env, n+"="+job.Environment.Variables[n])
	}
	for _, n := range sortedKeys(secrets) {
		env = append(env, n+"="+secrets[n])
	}
	return env, nil
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// layOut writes the suite's files, the runner's config (cfg) and reporter,
// and a link to the installed node_modules into dir.
func layOut(dir string, files []protocol.File, cfg string, modules string) error {
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f.Name), []byte(f.Content), 0o600); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, reporterFile), reporter, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, configFile), []byte(cfg), 0o600); err != nil {
		return err
	}
	return os.Symlink(modules, filepath.Join(dir, "node_modules"))
}

// config is the run's playwright.config.ts. A suite has no config of its
// own: how a run behaves is the fleet's decision. Every value in it is the
// runner's; the URL reaches it as BASE_URL.
func config(ui protocol.JobUI) string {
	trace, screenshot, video := "off", "only-on-failure", "retain-on-failure"
	if ui.Traces {
		trace = "retain-on-failure"
	}
	if ui.Artifacts == protocol.ArtifactsOff {
		screenshot, video = "off", "off"
	}
	return configOf(trace, screenshot, video, `/\.spec\.ts$/`)
}

// configOf is the config of every run: specs is the testMatch of the files
// that run after the setup files.
func configOf(trace, screenshot, video, specs string) string {
	return `// Written by taskboard-runner for this run.
import { defineConfig, devices } from "@playwright/test";

export default defineConfig({
  testDir: ".",
  outputDir: "./test-results",
  // One test at a time, in file order: specs share one deployment's data,
  // and NN- orders them.
  fullyParallel: false,
  workers: 1,
  forbidOnly: true,
  retries: 0,
  timeout: ` + fmt.Sprint(TestTimeout.Milliseconds()) + `,
  reporter: [["./` + reporterFile + `"]],
  use: {
    baseURL: process.env.BASE_URL,
    headless: true,
    trace: "` + trace + `",
    screenshot: "` + screenshot + `",
    video: "` + video + `",
  },
  projects: [
    // A setup file signs in once and saves the browser state; every spec
    // runs after it.
    { name: "setup", testMatch: /\.setup\.ts$/ },
    {
      name: "chromium",
      testMatch: ` + specs + `,
      use: { ...devices["Desktop Chrome"] },
      dependencies: ["setup"],
    },
  ],
});
`
}

// line is one line of the reporter (reporter.cjs).
type line struct {
	Total       int    `json:"total"`
	Message     string `json:"message"`
	File        string `json:"file"`
	Line        int    `json:"line"`
	Title       string `json:"title"`
	Status      string `json:"status"`
	Expected    string `json:"expected"`
	DurationMS  int64  `json:"duration_ms"`
	Error       string `json:"error"`
	Snapshot    string `json:"snapshot"`
	Attachments []struct {
		Name        string `json:"name"`
		Path        string `json:"path"`
		ContentType string `json:"content_type"`
	} `json:"attachments"`
}

const (
	prefixBegin = "@@tb-begin "
	prefixCase  = "@@tb-case "
	prefixError = "@@tb-error "
	// tailBytes is how much of Playwright's own output is kept, to say why
	// a run failed outside any test.
	tailBytes = 2 << 10
)

// play runs Playwright and reads the reporter's lines as they come. toTest
// turns a finished test into the next case, or says it is not one.
func play(ctx context.Context, dir string, env []string, red *apitest.Redactor, opt Options, onTest func(Test), toTest func(index int, l line) (Test, bool)) (Report, error) {
	cmd := exec.Command(opt.Command[0], opt.Command[1:]...)
	cmd.Dir = dir
	cmd.Env = env
	var stderr tail
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Report{}, err
	}
	setGroup(cmd)
	if err := cmd.Start(); err != nil {
		return Report{}, fmt.Errorf("Playwright could not be started (%v): run the runner's UI image, ghcr.io/risa-ai/taskboard-runner:<version>-ui", err)
	}
	done := make(chan struct{})
	go stopOnCancel(ctx, cmd, opt.KillAfter, done)

	var (
		rep   Report
		errs  []string
		other tail
	)
	r := bufio.NewReader(stdout)
	for {
		text, err := r.ReadString('\n')
		text = strings.TrimRight(text, "\r\n")
		switch {
		case strings.HasPrefix(text, prefixBegin):
			var l line
			if json.Unmarshal([]byte(text[len(prefixBegin):]), &l) == nil {
				rep.Total = l.Total
			}
		case strings.HasPrefix(text, prefixCase):
			var l line
			if json.Unmarshal([]byte(text[len(prefixCase):]), &l) == nil {
				if t, ok := toTest(len(rep.Tests), l); ok {
					rep.Tests = append(rep.Tests, t)
					onTest(t)
				}
			}
		case strings.HasPrefix(text, prefixError):
			var l line
			if json.Unmarshal([]byte(text[len(prefixError):]), &l) == nil && len(errs) < 3 {
				errs = append(errs, cut(red.String(l.Message), MaxReason))
			}
		case text != "":
			_, _ = other.Write([]byte(text + "\n"))
		}
		if err != nil {
			break
		}
	}
	waitErr := cmd.Wait()
	close(done)
	killGroup(cmd) // a browser Playwright left behind
	if rep.Total < len(rep.Tests) {
		rep.Total = len(rep.Tests)
	}

	failed := false
	for _, t := range rep.Tests {
		failed = failed || t.Case.Outcome == string(apitest.OutcomeFail)
	}
	switch {
	case failed || ctx.Err() != nil:
	case len(errs) > 0:
		rep.Problem = strings.Join(errs, "; ")
	case waitErr != nil:
		out := strings.TrimSpace(stderr.String() + other.String())
		rep.Problem = cut(red.String(fmt.Sprintf("Playwright exited with %v: %s", waitErr, out)), MaxReason)
	}
	return rep, nil
}

// testOf turns a reporter line into a test: the case masked and cut, and the
// failure's files kept within the caps, budget being what the run may still
// send.
func testOf(index int, l line, dir string, red *apitest.Redactor, budget *int64) Test {
	c := protocol.CaseResult{
		Index:      index,
		File:       l.File,
		Line:       l.Line,
		Name:       l.Title,
		Outcome:    outcome(l.Status, l.Expected),
		DurationMS: l.DurationMS,
		Reason:     cut(red.String(l.Error), MaxReason),
	}
	t := Test{}
	if c.Outcome == string(apitest.OutcomeFail) {
		c.Response = cut(red.String(l.Snapshot), MaxSnapshot)
		var left []string
		for _, a := range l.Attachments {
			limit, ok := protocol.ArtifactLimit(a.Name)
			if !ok {
				continue
			}
			fi, err := os.Lstat(a.Path)
			if err != nil || !fi.Mode().IsRegular() || !inside(dir, a.Path) {
				continue
			}
			switch {
			case fi.Size() > limit:
				left = append(left, fmt.Sprintf("the %s was left out: %s is over its %s cap", a.Name, mb(fi.Size()), mb(limit)))
			case fi.Size() > *budget:
				left = append(left, fmt.Sprintf("the %s was left out: the run's %s of files are spent", a.Name, mb(protocol.MaxRunArtifactBytes)))
			default:
				*budget -= fi.Size()
				t.Artifacts = append(t.Artifacts, Artifact{Index: index, Kind: a.Name, Path: a.Path, ContentType: a.ContentType, Size: fi.Size()})
			}
		}
		if len(left) > 0 {
			c.Reason = strings.TrimPrefix(c.Reason+"; "+strings.Join(left, "; "), "; ")
		}
	}
	t.Case = c
	return t
}

// outcome maps Playwright's status onto apitest's outcomes. A test marked
// test.fail() that fails is ok: it did what it said it would.
func outcome(status, expected string) string {
	switch {
	case status == "skipped":
		return string(apitest.OutcomeSkip)
	case status == expected:
		return string(apitest.OutcomeOK)
	}
	return string(apitest.OutcomeFail)
}

// inside reports whether path is within dir: a file outside the run's
// directory is never sent, whatever a line names.
func inside(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func mb(n int64) string {
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}

// cut keeps the first n bytes of s, backing off to a character boundary.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "… (cut)"
}

// stopOnCancel stops Playwright when ctx ends: SIGTERM to its process
// group, and SIGKILL if it is still there after killAfter.
func stopOnCancel(ctx context.Context, cmd *exec.Cmd, killAfter time.Duration, done <-chan struct{}) {
	select {
	case <-done:
		return
	case <-ctx.Done():
	}
	terminateGroup(cmd)
	t := time.NewTimer(killAfter)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		killGroup(cmd)
	}
}

// tail keeps the last tailBytes written to it.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > tailBytes {
		t.b = t.b[len(t.b)-tailBytes:]
	}
	return len(p), nil
}

func (t *tail) String() string { return strings.ToValidUTF8(string(t.b), "") }
