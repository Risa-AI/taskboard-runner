//go:build unix

package uirun

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Risa-AI/taskboard-runner/pkg/apitest"
	"github.com/Risa-AI/taskboard-runner/pkg/protocol"
	"github.com/stretchr/testify/require"
)

const secret = "pw-ui-secret-4821"

// fake puts an npx on PATH that runs script in the run's directory in place
// of Playwright, and returns the options that find it. out is a directory
// the script may write to ($OUT), outside the run's directory.
func fake(t *testing.T, script string) (Options, string) {
	t.Helper()
	bin, out, modules := t.TempDir(), t.TempDir(), t.TempDir()
	body := "#!/bin/sh\nOUT=" + out + "\n" + script + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "npx"), []byte(body), 0o755))
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	return Options{Modules: modules, KillAfter: 300 * time.Millisecond}, out
}

// caseLine is what the reporter prints for one test.
func caseLine(t *testing.T, v map[string]interface{}) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return "echo '" + prefixCase + strings.ReplaceAll(string(b), "'", `'\''`) + "'"
}

func uiJob(files ...protocol.File) protocol.Job {
	if len(files) == 0 {
		files = []protocol.File{
			{Name: "01-login.setup.ts", Content: "import { test } from '@playwright/test';\n"},
			{Name: "02-orders.spec.ts", Content: "import { test } from '@playwright/test';\n"},
		}
	}
	return protocol.Job{
		RunID:       "run-u",
		Kind:        protocol.KindUI,
		Suite:       protocol.Suite{Files: files},
		Environment: protocol.JobEnvironment{Name: "staging", BaseURL: "https://api.example.test", Variables: map[string]string{"ADMIN_EMAIL": "qa@example.test"}},
		UI:          &protocol.JobUI{URL: "https://app.example.test", Artifacts: protocol.ArtifactsOnFailure},
	}
}

func run(t *testing.T, ctx context.Context, job protocol.Job, opt Options) (Report, []Test, error) {
	t.Helper()
	var seen []Test
	rep, err := Run(ctx, t.TempDir(), job, map[string]string{"ADMIN_PASSWORD": secret}, apitest.NewRedactor([]string{secret}), opt, func(tt Test) { seen = append(seen, tt) })
	return rep, seen, err
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	require.NoError(t, err)
	return string(b)
}

// What a spec sees is the whole of what the runner chose to give it: the
// frontend, the API, CI, the environment's variables and secrets, and enough
// to start node. The fleet token, and anything else the runner was started
// with, must not reach a spec, which is code the runner did not write.
func TestRun_PlaywrightGetsOnlyItsEnvironment(t *testing.T) {
	opt, out := fake(t, `env > "$OUT/env"; echo '@@tb-begin {"total":1}'`)
	t.Setenv("TB_FLEET_TOKEN", "tbf_fleet-token-must-not-pass")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "host-credential-must-not-pass")
	t.Setenv("HOME", "/home/runner")
	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", "/ms-playwright")
	_, _, err := run(t, context.Background(), uiJob(), opt)
	require.NoError(t, err)

	env := map[string]string{}
	for _, l := range strings.Split(readFile(t, filepath.Join(out, "env")), "\n") {
		if k, v, ok := strings.Cut(l, "="); ok {
			env[k] = v
		}
	}
	require.NotContains(t, env, "TB_FLEET_TOKEN")
	require.NotContains(t, env, "AWS_SECRET_ACCESS_KEY")
	for k, v := range map[string]string{
		"BASE_URL":                 "https://app.example.test",
		"API_URL":                  "https://api.example.test",
		"CI":                       "1",
		"ADMIN_EMAIL":              "qa@example.test",
		"ADMIN_PASSWORD":           secret,
		"HOME":                     "/home/runner",
		"PLAYWRIGHT_BROWSERS_PATH": "/ms-playwright",
	} {
		require.Equal(t, v, env[k], k)
	}
	require.Equal(t, os.Getenv("PATH"), env["PATH"], "node is found as the runner finds it")
}

// The run's directory holds the suite's files, the runner's own config and
// reporter, and the image's node_modules, linked; a suite never brings a
// config of its own.
func TestRun_LaysOutTheSuiteWithTheRunnersConfig(t *testing.T) {
	opt, out := fake(t, `ls -A > "$OUT/ls"; readlink node_modules > "$OUT/link"; cp playwright.config.ts tb-reporter.cjs "$OUT/"; echo "$*" > "$OUT/args"`)
	_, _, err := run(t, context.Background(), uiJob(), opt)
	require.NoError(t, err)
	require.Equal(t, "01-login.setup.ts\n02-orders.spec.ts\nnode_modules\nplaywright.config.ts\ntb-reporter.cjs\n", readFile(t, filepath.Join(out, "ls")))
	require.Equal(t, opt.Modules+"\n", readFile(t, filepath.Join(out, "link")))
	require.Equal(t, "--no playwright test\n", readFile(t, filepath.Join(out, "args")), "npx must never download a Playwright")
	require.Equal(t, string(reporter), readFile(t, filepath.Join(out, "tb-reporter.cjs")))
	cfg := readFile(t, filepath.Join(out, "playwright.config.ts"))
	for _, want := range []string{
		"workers: 1,", "forbidOnly: true,", "retries: 0,", "timeout: 60000,",
		`reporter: [["./tb-reporter.cjs"]],`, "baseURL: process.env.BASE_URL,",
		`trace: "off",`, `screenshot: "only-on-failure",`, `video: "retain-on-failure",`,
		`{ name: "setup", testMatch: /\.setup\.ts$/ },`, `dependencies: ["setup"],`,
	} {
		require.Contains(t, cfg, want)
	}
}

// A trace records what was typed, so it is on only when the environment
// asks; artifacts off means no screenshot and no video at all.
func TestConfig_TracesAndArtifactsFollowTheEnvironment(t *testing.T) {
	cfg := config(protocol.JobUI{Traces: true, Artifacts: protocol.ArtifactsOff})
	require.Contains(t, cfg, `trace: "retain-on-failure",`)
	require.Contains(t, cfg, `screenshot: "off",`)
	require.Contains(t, cfg, `video: "off",`)
	cfg = config(protocol.JobUI{Artifacts: protocol.ArtifactsOnFailure})
	require.Contains(t, cfg, `trace: "off",`)
}

// Each reporter line becomes a case as it arrives, numbered in order, with
// Playwright's statuses mapped onto ok, skip and fail; a test that was meant
// to fail and did is ok. A failure's error and page snapshot are masked
// before anything sees them.
func TestRun_EachTestIsACaseMaskedAsItEnds(t *testing.T) {
	script := strings.Join([]string{
		`echo '@@tb-begin {"total":5}'`,
		`echo 'some other output'`,
		caseLine(t, map[string]interface{}{"file": "01-login.setup.ts", "line": 2, "title": "sign in", "status": "passed", "expected": "passed", "duration_ms": 120}),
		caseLine(t, map[string]interface{}{"file": "02-orders.spec.ts", "line": 9, "title": "orders › shows the total", "status": "failed", "expected": "passed", "duration_ms": 1071,
			"error": "Error: expected Total: 4 near " + secret, "snapshot": "- button \"Pay " + secret + "\""}),
		caseLine(t, map[string]interface{}{"file": "02-orders.spec.ts", "line": 13, "title": "orders › later", "status": "skipped", "expected": "skipped"}),
		caseLine(t, map[string]interface{}{"file": "02-orders.spec.ts", "line": 14, "title": "orders › known bug", "status": "failed", "expected": "failed", "error": "Error: expected 2"}),
		caseLine(t, map[string]interface{}{"file": "02-orders.spec.ts", "line": 20, "title": "orders › slow", "status": "timedOut", "expected": "passed", "error": "Test timeout of 60000ms exceeded."}),
	}, "\n")
	opt, _ := fake(t, script)
	rep, seen, err := run(t, context.Background(), uiJob(), opt)
	require.NoError(t, err)
	require.Equal(t, 5, rep.Total)
	require.Len(t, seen, 5)
	require.Equal(t, rep.Tests, seen, "every test is handed over as it ends")
	var outcomes []string
	for i, tt := range seen {
		require.Equal(t, i, tt.Case.Index)
		outcomes = append(outcomes, tt.Case.Outcome)
	}
	require.Equal(t, []string{"ok", "fail", "skip", "ok", "fail"}, outcomes)
	failed := seen[1].Case
	require.Equal(t, protocol.CaseResult{
		Index: 1, File: "02-orders.spec.ts", Line: 9, Name: "orders › shows the total", Outcome: "fail", DurationMS: 1071,
		Reason: "Error: expected Total: 4 near [redacted]", Response: `- button "Pay [redacted]"`,
	}, failed)
	require.Empty(t, seen[3].Case.Response, "a test that did what it said keeps no snapshot")
	require.Empty(t, rep.Problem, "a failed test explains the run")
}

// A failure's error is cut to 2 KB and its snapshot to 16 KB, after
// masking: a cut first could leave half a secret on its edge.
func TestRun_AFailuresTextIsCut(t *testing.T) {
	script := caseLine(t, map[string]interface{}{"file": "02-a.spec.ts", "title": "a", "status": "failed", "expected": "passed",
		"error": strings.Repeat("e", MaxReason-4) + secret, "snapshot": strings.Repeat("s", 20<<10)})
	opt, _ := fake(t, script)
	_, seen, err := run(t, context.Background(), uiJob(), opt)
	require.NoError(t, err)
	c := seen[0].Case
	require.NotContains(t, c.Reason, secret[:4])
	require.True(t, strings.HasSuffix(c.Reason, "… (cut)"))
	require.LessOrEqual(t, len(c.Reason), MaxReason+len("… (cut)"))
	require.Equal(t, MaxSnapshot+len("… (cut)"), len(c.Response))
}

// A failure's screenshot, video and trace are kept for upload; a passing
// test's are not, nor is anything outside the run's directory, nor a file
// past its cap, which the case's reason names instead.
func TestRun_KeepsAFailuresFilesWithinTheCaps(t *testing.T) {
	script := strings.Join([]string{
		`mkdir -p test-results/a test-results/b`,
		`head -c 1000 /dev/zero > test-results/a/test-failed-1.png`,
		`head -c 2000 /dev/zero > test-results/a/video.webm`,
		`head -c 3000 /dev/zero > test-results/a/trace.zip`,
		`head -c 6291456 /dev/zero > test-results/b/test-failed-1.png`,
		`ln -s /etc/hostname test-results/a/link.png`,
		`head -c 10 /dev/zero > ../outside.png`,
		`echo '@@tb-begin {"total":3}'`,
		`echo '` + prefixCase + `{"file":"02-a.spec.ts","title":"passes","status":"passed","expected":"passed","attachments":[{"name":"screenshot","path":"'$PWD'/test-results/a/test-failed-1.png","content_type":"image/png"}]}'`,
		`echo '` + prefixCase + `{"file":"02-a.spec.ts","title":"fails","status":"failed","expected":"passed","error":"boom","attachments":[` +
			`{"name":"screenshot","path":"'$PWD'/test-results/a/test-failed-1.png","content_type":"image/png"},` +
			`{"name":"video","path":"'$PWD'/test-results/a/video.webm","content_type":"video/webm"},` +
			`{"name":"trace","path":"'$PWD'/test-results/a/trace.zip","content_type":"application/zip"},` +
			`{"name":"error-context","path":"'$PWD'/test-results/a/error-context.md","content_type":"text/markdown"},` +
			`` +
			`{"name":"screenshot","path":"'$PWD'/test-results/a/link.png","content_type":"image/png"},` +
			`{"name":"screenshot","path":"'$PWD'/../outside.png","content_type":"image/png"}]}'`,
		`echo '` + prefixCase + `{"file":"02-a.spec.ts","title":"big","status":"failed","expected":"passed","error":"boom","attachments":[{"name":"screenshot","path":"'$PWD'/test-results/b/test-failed-1.png","content_type":"image/png"}]}'`,
	}, "\n")
	opt, _ := fake(t, script)
	_, seen, err := run(t, context.Background(), uiJob(), opt)
	require.NoError(t, err)
	require.Len(t, seen, 3)
	require.Empty(t, seen[0].Artifacts, "a passing test's files are not sent")
	var kept []string
	for _, a := range seen[1].Artifacts {
		require.Equal(t, 1, a.Index)
		kept = append(kept, a.Kind+":"+filepath.Base(a.Path)+":"+strconv.FormatInt(a.Size, 10)+":"+a.ContentType)
	}
	require.Equal(t, []string{"screenshot:test-failed-1.png:1000:image/png", "video:video.webm:2000:video/webm", "trace:trace.zip:3000:application/zip"}, kept)
	require.Equal(t, "boom", seen[1].Case.Reason)
	require.Empty(t, seen[2].Artifacts)
	require.Equal(t, "boom; the screenshot was left out: 6.0 MB is over its 5.0 MB cap", seen[2].Case.Reason)
}

// The run's 100 MB are shared: once spent, a later failure's file is left
// out and its reason says so.
func TestTestOf_TheRunsBudgetIsShared(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "shot.png")
	require.NoError(t, os.WriteFile(p, make([]byte, 600), 0o600))
	l := line{Title: "a", Status: "failed", Expected: "passed"}
	l.Attachments = append(l.Attachments, struct {
		Name        string `json:"name"`
		Path        string `json:"path"`
		ContentType string `json:"content_type"`
	}{"screenshot", p, "image/png"})
	budget := int64(1000)
	red := apitest.NewRedactor(nil)
	first := testOf(0, l, dir, red, &budget)
	require.Len(t, first.Artifacts, 1)
	require.Equal(t, int64(400), budget)
	second := testOf(1, l, dir, red, &budget)
	require.Empty(t, second.Artifacts)
	require.Equal(t, "the screenshot was left out: the run's 100.0 MB of files are spent", second.Case.Reason)
}

// Every refusal comes before Playwright starts, says what to fix, and
// never holds a value.
func TestRun_RefusesBeforePlaywrightStarts(t *testing.T) {
	spec := protocol.File{Name: "02-a.spec.ts", Content: "import { test } from '@playwright/test';\n"}
	for _, tc := range []struct {
		name string
		edit func(*protocol.Job, *Options)
		want string
	}{
		{"a bad file", func(j *protocol.Job, _ *Options) { j.Suite.Files = append(j.Suite.Files, protocol.File{Name: "x.ts"}) }, "the suite has 1 problem(s): x.ts: name it"},
		{"no spec", func(j *protocol.Job, _ *Options) { j.Suite.Files = j.Suite.Files[:1] }, "the suite has no .spec.ts file"},
		{"no UI settings", func(j *protocol.Job, _ *Options) { j.UI = nil }, "the job has no UI settings"},
		{"no UI URL", func(j *protocol.Job, _ *Options) { j.UI.URL = "" }, "the environment's UI URL is not an http(s) address"},
		{"a UI URL without http", func(j *protocol.Job, _ *Options) { j.UI.URL = "file:///etc/passwd" }, "the environment's UI URL is not an http(s) address"},
		{"unknown artifacts", func(j *protocol.Job, _ *Options) { j.UI.Artifacts = "always" }, `artifacts "always" is neither "failure" nor "off"`},
		{"a variable the runner sets", func(j *protocol.Job, _ *Options) { j.Environment.Variables["PATH"] = "/evil" }, "variable PATH would replace the runner's own PATH"},
		{"NODE_OPTIONS", func(j *protocol.Job, _ *Options) { j.Environment.Variables["NODE_OPTIONS"] = "--require x" }, "variable NODE_OPTIONS would replace the runner's own NODE_OPTIONS"},
		{"a secret named as a variable", func(j *protocol.Job, _ *Options) { j.Environment.Variables["ADMIN_PASSWORD"] = "plain" }, "secret ADMIN_PASSWORD would replace variable ADMIN_PASSWORD"},
		{"not an env name", func(j *protocol.Job, _ *Options) { j.Environment.Variables["admin-email"] = "x" }, `variable "admin-email" is not a name a spec can read`},
		{"no Playwright", func(_ *protocol.Job, o *Options) { o.Modules = "/nonexistent/node_modules" }, "Playwright is not installed here (/nonexistent/node_modules is missing): run the runner's UI image"},
		{"no npx", func(_ *protocol.Job, o *Options) { o.Command = []string{"/nonexistent/npx"} }, "Playwright could not be started"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opt, out := fake(t, `touch "$OUT/started"`)
			j := uiJob(protocol.File{Name: "01-login.setup.ts", Content: "import { test } from '@playwright/test';\n"}, spec)
			tc.edit(&j, &opt)
			_, seen, err := run(t, context.Background(), j, opt)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.want)
			require.NotContains(t, err.Error(), secret)
			require.Empty(t, seen)
			require.NoFileExists(t, filepath.Join(out, "started"))
		})
	}
}

// A run that fails outside any test -- a spec that does not compile, or
// Playwright exiting with no failed test -- says why, masked, so the run is
// not read as passed.
func TestRun_AProblemOutsideAnyTestIsReported(t *testing.T) {
	opt, _ := fake(t, `echo '@@tb-begin {"total":0}'; echo '@@tb-error {"message":"SyntaxError: 02-a.spec.ts: Unexpected token near `+secret+`"}'; exit 1`)
	rep, seen, err := run(t, context.Background(), uiJob(), opt)
	require.NoError(t, err)
	require.Empty(t, seen)
	require.Equal(t, "SyntaxError: 02-a.spec.ts: Unexpected token near [redacted]", rep.Problem)

	opt, _ = fake(t, `echo "Error: browserType.launch: Executable doesn't exist ($ADMIN_PASSWORD)" >&2; exit 3`)
	rep, _, err = run(t, context.Background(), uiJob(), opt)
	require.NoError(t, err)
	require.Equal(t, "Playwright exited with exit status 3: Error: browserType.launch: Executable doesn't exist ([redacted])", rep.Problem)

	opt, _ = fake(t, caseLine(t, map[string]interface{}{"title": "a", "status": "passed", "expected": "passed"}))
	rep, _, err = run(t, context.Background(), uiJob(), opt)
	require.NoError(t, err)
	require.Empty(t, rep.Problem, "a clean exit is no problem")
}

// gone reports whether a process has ended: no longer there, or a zombie
// whose parent is gone too, left for an init that may not reap it (a
// container's first process often does not).
func gone(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return true
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	return i >= 0 && i+2 < len(s) && s[i+2] == 'Z'
}

func childPID(t *testing.T, out string) int {
	t.Helper()
	var pid int
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(filepath.Join(out, "child"))
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil
	}, 5*time.Second, 5*time.Millisecond)
	return pid
}

// A stop reaches Playwright's whole process group -- node, its worker, the
// browser -- not only npx, or a browser would outlive the run.
func TestRun_AStopEndsPlaywrightAndItsChildren(t *testing.T) {
	opt, out := fake(t, `sleep 30 & echo $! > "$OUT/child"; wait`)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _, _, _ = run(t, ctx, uiJob(), opt) }()
	pid := childPID(t, out)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after a stop")
	}
	require.Eventually(t, func() bool { return gone(pid) }, 2*time.Second, 5*time.Millisecond, "the child outlived the run")
}

// Playwright gets SIGTERM first, and SIGKILL if it is still there after
// KillAfter.
func TestRun_AStopIgnoredIsAKill(t *testing.T) {
	opt, out := fake(t, `trap '' TERM; sleep 30 & echo $! > "$OUT/child"; wait`)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _, _, _ = run(t, ctx, uiJob(), opt) }()
	pid := childPID(t, out)
	stopped := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after a kill")
	}
	require.GreaterOrEqual(t, time.Since(stopped), opt.KillAfter, "SIGTERM came first")
	require.Eventually(t, func() bool { return gone(pid) }, 2*time.Second, 5*time.Millisecond)
}

// The version check runs beside the installed node_modules and reads
// Playwright's answer; one that fails, or a runner with no node_modules at
// all, has no ui capability.
func TestAvailable_AsksTheInstalledPlaywright(t *testing.T) {
	opt, out := fake(t, `pwd > "$OUT/pwd"; echo "$*" > "$OUT/args"; echo 'Version 1.63.0'`)
	v, ok := Available(context.Background(), opt)
	require.True(t, ok)
	require.Equal(t, "1.63.0", v)
	require.Equal(t, filepath.Dir(opt.Modules)+"\n", readFile(t, filepath.Join(out, "pwd")))
	require.Equal(t, "--no -- playwright --version\n", readFile(t, filepath.Join(out, "args")))

	opt, _ = fake(t, `echo 'npm error could not determine executable to run' >&2; exit 1`)
	_, ok = Available(context.Background(), opt)
	require.False(t, ok)

	// npx answering --version itself prints npm's version: not Playwright.
	opt, _ = fake(t, `echo '11.19.0'`)
	_, ok = Available(context.Background(), opt)
	require.False(t, ok)

	opt, out = fake(t, `touch "$OUT/asked"`)
	opt.Modules = filepath.Join(t.TempDir(), "node_modules") // its folder is there, node_modules is not
	_, ok = Available(context.Background(), opt)
	require.False(t, ok)
	require.NoFileExists(t, filepath.Join(out, "asked"))
}
