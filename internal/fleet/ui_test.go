//go:build unix

package fleet

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Risa-AI/taskboard-runner/internal/uirun"
	"github.com/Risa-AI/taskboard-runner/pkg/protocol"
	"github.com/stretchr/testify/require"
)

// fakePlaywright puts an npx on PATH that runs script in the run's
// directory in place of Playwright, and answers the runner's version check
// at start; $OUT is a directory outside the run's.
func fakePlaywright(t *testing.T, script string) (uirun.Options, string) {
	t.Helper()
	bin, out, modules := t.TempDir(), t.TempDir(), t.TempDir()
	body := "#!/bin/sh\nif [ \"$*\" = '--no -- playwright --version' ]; then echo 'Version 1.63.0'; exit 0; fi\nOUT=" + out + "\n" + script + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "npx"), []byte(body), 0o755))
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	return uirun.Options{Modules: modules, KillAfter: 300 * time.Millisecond}, out
}

func uiJob(id string) protocol.Job {
	return protocol.Job{
		RunID: id,
		Kind:  protocol.KindUI,
		Suite: protocol.Suite{Files: []protocol.File{
			{Name: "01-login.setup.ts", Content: "import { test } from '@playwright/test';\n"},
			{Name: "02-orders.spec.ts", Content: "import { test } from '@playwright/test';\n"},
		}},
		Environment: protocol.JobEnvironment{Name: "staging", BaseURL: "https://api.example.test", Variables: map[string]string{"ADMIN_EMAIL": "qa@example.test"}},
		UI:          &protocol.JobUI{URL: "https://app.example.test", Artifacts: protocol.ArtifactsOnFailure},
		TimeoutS:    60,
		LeaseS:      120,
	}
}

const uiEnvs = "staging:\n  ADMIN_PASSWORD: \"" + fileSecret + "\"\n"

// A whole UI run: each test posted as it ends and masked, then the failure's
// screenshot and video uploaded with its case's index, then the run
// completed with the API runner's summary. The secret from the environments
// file reaches the spec and nothing taskboard is sent; the fleet token
// reaches neither.
func TestRun_AUIRunPostsEachTestThenItsFilesThenCompletes(t *testing.T) {
	t.Setenv("TB_FLEET_TOKEN", fleetToken)
	opt, out := fakePlaywright(t, strings.Join([]string{
		`env > "$OUT/env"`,
		`mkdir -p test-results/b`,
		`printf 'PNG-bytes' > test-results/b/test-failed-1.png`,
		`printf 'WEBM-bytes-longer' > test-results/b/video.webm`,
		`echo '@@tb-begin {"total":3}'`,
		`echo '@@tb-case {"file":"01-login.setup.ts","line":2,"title":"sign in","status":"passed","expected":"passed","duration_ms":100}'`,
		`echo '@@tb-case {"file":"02-orders.spec.ts","line":9,"title":"orders › total","status":"failed","expected":"passed","duration_ms":900,` +
			`"error":"Error: saw '"$ADMIN_PASSWORD"'","snapshot":"- button \"Pay '"$ADMIN_PASSWORD"'\"","attachments":[` +
			`{"name":"screenshot","path":"'$PWD'/test-results/b/test-failed-1.png","content_type":"image/png"},` +
			`{"name":"video","path":"'$PWD'/test-results/b/video.webm","content_type":"video/webm"}]}'`,
		`exit 1`,
	}, "\n"))
	tb := newTaskboard(t)
	tb.addJob(uiJob("run-u1"))
	startWith(t, tb, envFile(t, uiEnvs), func(c *Config) { c.UI = opt })
	c := tb.waitDone(t, "run-u1")

	require.Equal(t, protocol.Summary{Verdict: "failed", Total: 3, OK: 1, Failed: 1, NotRun: 1}, c.Summary)
	require.Empty(t, c.Error)
	tb.mu.Lock()
	defer tb.mu.Unlock()
	require.Equal(t, []string{"cases run-u1", "cases run-u1", "artifacts run-u1", "artifacts run-u1", "complete run-u1"}, tb.calls,
		"tests as they end, then the files, then the run")
	failed := tb.cases["run-u1"][1]
	require.Equal(t, "fail", failed.Outcome)
	require.Equal(t, "orders › total", failed.Name)
	require.Equal(t, "Error: saw [redacted]", failed.Reason)
	require.Equal(t, `- button "Pay [redacted]"`, failed.Response)
	for _, b := range tb.bodies {
		require.NotContains(t, b, fileSecret)
	}
	got := tb.artifacts["run-u1"]
	require.Len(t, got, 2)
	require.Equal(t, artifact{index: "1", kind: "screenshot", name: "test-failed-1.png", contentType: "image/png", body: []byte("PNG-bytes")}, got[0])
	require.Equal(t, artifact{index: "1", kind: "video", name: "video.webm", contentType: "video/webm", body: []byte("WEBM-bytes-longer")}, got[1])
	require.Zero(t, tb.badHeader, "uploads carry the fleet token and the protocol version too")

	env := readOut(t, out, "env")
	require.Contains(t, env, "ADMIN_PASSWORD="+fileSecret+"\n")
	require.NotContains(t, env, "TB_FLEET_TOKEN")
	require.NotContains(t, env, fleetToken)
}

func readOut(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	require.NoError(t, err)
	return string(b)
}

// One test may take longer than the run's lease. While nothing is posted
// the runner sends an empty list of cases, which taskboard stores nothing
// for and takes as the run being alive.
func TestRun_AUIRunThatPostsNothingKeepsItsLease(t *testing.T) {
	opt, _ := fakePlaywright(t, `sleep 1; echo '@@tb-case {"title":"slow","status":"passed","expected":"passed"}'`)
	tb := newTaskboard(t)
	tb.addJob(uiJob("run-u2"))
	startWith(t, tb, envFile(t, uiEnvs), func(c *Config) { c.UI = opt; c.KeepAlive = 100 * time.Millisecond })
	c := tb.waitDone(t, "run-u2")
	require.Equal(t, "passed", c.Summary.Verdict)
	tb.mu.Lock()
	defer tb.mu.Unlock()
	require.GreaterOrEqual(t, tb.keepAlives["run-u2"], 3)
	require.Len(t, tb.cases["run-u2"], 1)
}

// A cancel from the heartbeat stops Playwright, and nothing more is posted
// about the run.
func TestRun_AUIRunCancelledFromTheHeartbeatStopsPlaywright(t *testing.T) {
	opt, out := fakePlaywright(t, `trap 'touch "$OUT/term"; exit 143' TERM; touch "$OUT/started"; sleep 30 & wait`)
	tb := newTaskboard(t)
	tb.addJob(uiJob("run-u3"))
	startWith(t, tb, envFile(t, uiEnvs), func(c *Config) { c.UI = opt })
	eventually(t, "Playwright to start", func() bool { _, err := os.Stat(filepath.Join(out, "started")); return err == nil })
	tb.mu.Lock()
	tb.cancel["run-u3"] = true
	tb.mu.Unlock()
	eventually(t, "Playwright to be told to stop", func() bool { _, err := os.Stat(filepath.Join(out, "term")); return err == nil })
	eventually(t, "the runner to claim again", func() bool { tb.mu.Lock(); defer tb.mu.Unlock(); return tb.claims >= 3 })
	tb.mu.Lock()
	defer tb.mu.Unlock()
	require.NotContains(t, tb.completes, "run-u3")
	require.Empty(t, tb.artifacts["run-u3"])
}

// A runner without Playwright (the API image) refuses a UI run, saying which
// image runs it, rather than fail it as a broken suite.
func TestRun_AUIRunWithoutPlaywrightIsRefused(t *testing.T) {
	tb := newTaskboard(t)
	tb.addJob(uiJob("run-u4"))
	startWith(t, tb, envFile(t, uiEnvs), func(c *Config) { c.UI = uirun.Options{Modules: "/nonexistent/node_modules"} })
	c := tb.waitDone(t, "run-u4")
	require.Equal(t, "refused", c.Summary.Verdict)
	require.Contains(t, c.Error, "Playwright is not installed here")
	require.Contains(t, c.Error, "-ui")
}

// An environment this fleet holds no secrets for is refused as for an API
// run, naming it.
func TestRun_AUIRunForAnUnknownEnvironmentIsRefused(t *testing.T) {
	opt, out := fakePlaywright(t, `touch "$OUT/started"`)
	tb := newTaskboard(t)
	j := uiJob("run-u5")
	j.Environment.Name = "production"
	tb.addJob(j)
	startWith(t, tb, envFile(t, uiEnvs), func(c *Config) { c.UI = opt })
	c := tb.waitDone(t, "run-u5")
	require.Equal(t, "refused", c.Summary.Verdict)
	require.Contains(t, c.Error, `environment "production"`)
	require.NoFileExists(t, filepath.Join(out, "started"))
}

// Playwright failing outside any test (a spec that does not compile) fails
// the run with the reason, masked: no test failed, but the run did not pass.
func TestRun_AUIRunThatFailsOutsideAnyTestFails(t *testing.T) {
	opt, _ := fakePlaywright(t, `echo '@@tb-begin {"total":0}'; echo '@@tb-error {"message":"SyntaxError: 02-orders.spec.ts near '"$ADMIN_PASSWORD"'"}'; exit 1`)
	tb := newTaskboard(t)
	tb.addJob(uiJob("run-u6"))
	startWith(t, tb, envFile(t, uiEnvs), func(c *Config) { c.UI = opt })
	c := tb.waitDone(t, "run-u6")
	require.Equal(t, "failed", c.Summary.Verdict)
	require.Equal(t, "SyntaxError: 02-orders.spec.ts near [redacted]", c.Error)
}

// A runner reports ui on its heartbeat only when its Playwright answers, so
// taskboard never sends a ui job to the API image; the start line says which
// it is.
func TestRun_TheHeartbeatSaysWhetherPlaywrightIsHere(t *testing.T) {
	opt, _ := fakePlaywright(t, `exit 1`)
	tb := newTaskboard(t)
	log, _ := startWith(t, tb, envFile(t, uiEnvs), func(c *Config) { c.UI = opt })
	require.Equal(t, []string{"api", "ui"}, firstHeartbeat(t, tb).Capabilities)
	require.Contains(t, log.String(), "runs api and ui jobs (Playwright 1.63.0)")

	tb = newTaskboard(t)
	log, _ = startWith(t, tb, envFile(t, uiEnvs), func(c *Config) { c.UI = uirun.Options{Modules: "/nonexistent/node_modules"} })
	require.Equal(t, []string{"api"}, firstHeartbeat(t, tb).Capabilities)
	require.Contains(t, log.String(), "runs api jobs (no Playwright here: ui jobs need the runner's -ui image)")
}

// firstHeartbeat waits for the runner's first heartbeat and returns it,
// copied out so no assertion runs while the fake taskboard is locked.
func firstHeartbeat(t *testing.T, tb *fakeTaskboard) protocol.Heartbeat {
	t.Helper()
	eventually(t, "a heartbeat", func() bool { tb.mu.Lock(); defer tb.mu.Unlock(); return len(tb.heartbeats) > 0 })
	tb.mu.Lock()
	defer tb.mu.Unlock()
	return tb.heartbeats[0]
}
