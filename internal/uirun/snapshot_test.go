//go:build unix

package uirun

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Risa-AI/taskboard-runner/pkg/apitest"
	"github.com/Risa-AI/taskboard-runner/pkg/protocol"
	"github.com/stretchr/testify/require"
)

func snapshotJob(paths ...string) protocol.Job {
	j := uiJob(
		protocol.File{Name: "01-login.setup.ts", Content: "import { test } from '@playwright/test';\n"},
		protocol.File{Name: "09-helpers.ts", Content: "export const x = 1;\n"},
	)
	j.Kind = protocol.KindSnapshot
	j.UI.Artifacts = protocol.ArtifactsOff
	j.Paths = paths
	return j
}

func snap(t *testing.T, job protocol.Job, opt Options) (Report, []Test, error) {
	t.Helper()
	var seen []Test
	rep, err := Snapshot(context.Background(), t.TempDir(), job, map[string]string{"ADMIN_PASSWORD": secret}, apitest.NewRedactor([]string{secret}), opt, func(tt Test) { seen = append(seen, tt) })
	return rep, seen, err
}

// A snapshot job runs the suite's setup files and a spec of the runner's
// own, one test per path, in a browser signed in as a setup left it; a
// suite needs no spec of its own. Nothing is recorded but the pages: a
// trace or a video would hold what the setup typed.
func TestSnapshot_LaysOutTheSetupAndTheRunnersSpec(t *testing.T) {
	opt, out := fake(t, `ls -A > "$OUT/ls"; cp playwright.config.ts tb-snapshot.spec.ts "$OUT/"; echo "$*" > "$OUT/args"`)
	j := snapshotJob("/orders", "/orders/new?draft=1")
	j.UI.Traces = true
	j.UI.Artifacts = protocol.ArtifactsOnFailure
	_, _, err := snap(t, j, opt)
	require.NoError(t, err)
	require.Equal(t, "01-login.setup.ts\n09-helpers.ts\nnode_modules\nplaywright.config.ts\ntb-reporter.cjs\ntb-snapshot.spec.ts\n", readFile(t, filepath.Join(out, "ls")))
	require.Equal(t, "--no playwright test\n", readFile(t, filepath.Join(out, "args")))
	cfg := readFile(t, filepath.Join(out, "playwright.config.ts"))
	for _, want := range []string{
		`trace: "off",`, `screenshot: "off",`, `video: "off",`, "forbidOnly: true,", "workers: 1,",
		`{ name: "setup", testMatch: /\.setup\.ts$/ },`, `testMatch: /(^|\/)tb-snapshot\.spec\.ts$/,`, `dependencies: ["setup"],`,
	} {
		require.Contains(t, cfg, want)
	}
	spec := readFile(t, filepath.Join(out, "tb-snapshot.spec.ts"))
	for _, want := range []string{
		`const paths: string[] = ["/orders","/orders/new?draft=1"];`,
		`path.resolve(".auth")`, `browser.newContext({ storageState: state() })`,
		`if (url.origin !== base.origin) throw`,
		`await page.locator("body").ariaSnapshot()`,
		`attach("tb-snapshot", { body: tree,`,
		`if (response && response.status() >= 400) throw`,
	} {
		require.Contains(t, spec, want)
	}
}

// Each path is a case as it ends: named by the path, ok or fail with the
// error, and the page in its response, masked and cut to 64 KB, whether or
// not it failed. The setup's own tests are not pages and are not cases; no
// file is ever kept for upload.
func TestSnapshot_EachPathIsACaseWithItsPageMasked(t *testing.T) {
	page := "- button \"Pay " + secret + "\"" // one line: the fake's echo would read a \n
	script := strings.Join([]string{
		`echo '@@tb-begin {"total":4}'`,
		caseLine(t, map[string]interface{}{"file": "01-login.setup.ts", "line": 2, "title": "sign in", "status": "passed", "expected": "passed", "snapshot": "- textbox \"Password\": " + secret}),
		caseLine(t, map[string]interface{}{"file": "tb-snapshot.spec.ts", "line": 21, "title": "/orders", "status": "passed", "expected": "passed", "duration_ms": 812, "snapshot": page,
			"attachments": []interface{}{map[string]interface{}{"name": "screenshot", "path": "/etc/hostname", "content_type": "image/png"}}}),
		caseLine(t, map[string]interface{}{"file": "tb-snapshot.spec.ts", "line": 21, "title": "/missing", "status": "failed", "expected": "passed", "duration_ms": 90,
			"error": "Error: /missing answered 404 near " + secret, "snapshot": "- heading \"Not found\""}),
		caseLine(t, map[string]interface{}{"file": "tb-snapshot.spec.ts", "line": 21, "title": "/big", "status": "passed", "expected": "passed", "snapshot": strings.Repeat("s", MaxPageSnapshot-4) + secret}),
		`exit 1`,
	}, "\n")
	opt, _ := fake(t, script)
	rep, seen, err := snap(t, snapshotJob("/orders", "/missing", "/big"), opt)
	require.NoError(t, err)
	require.Equal(t, 3, rep.Total, "one case per path, the setup's tests not counted")
	require.Len(t, seen, 3)
	require.Equal(t, rep.Tests, seen)
	require.Equal(t, protocol.CaseResult{Index: 0, Name: "/orders", Outcome: "ok", DurationMS: 812, Response: "- button \"Pay [redacted]\""}, seen[0].Case)
	require.Equal(t, protocol.CaseResult{Index: 1, Name: "/missing", Outcome: "fail", DurationMS: 90, Reason: "Error: /missing answered 404 near [redacted]", Response: "- heading \"Not found\""}, seen[1].Case)
	big := seen[2].Case.Response
	require.True(t, strings.HasSuffix(big, "… (cut)"))
	require.Equal(t, MaxPageSnapshot+len("… (cut)"), len(big), "a page is kept to 64 KB, not a failure's 16 KB")
	require.NotContains(t, big, secret[:4], "masked before it is cut")
	for _, tt := range seen {
		require.Empty(t, tt.Artifacts)
	}
	require.Empty(t, rep.Problem, "a page that failed explains the run")
}

// A setup that fails means no page was opened signed in: the run fails
// naming the setup file, with its error masked, rather than read as pages
// that merely did not load.
func TestSnapshot_AFailedSetupFailsTheRunNamingIt(t *testing.T) {
	script := strings.Join([]string{
		`echo '@@tb-begin {"total":3}'`,
		caseLine(t, map[string]interface{}{"file": "01-login.setup.ts", "line": 2, "title": "sign in", "status": "timedOut", "expected": "passed",
			"error": "Error: getByLabel('Password') not found; typed " + secret}),
		caseLine(t, map[string]interface{}{"file": "02-other.setup.ts", "line": 2, "title": "sign in again", "status": "failed", "expected": "passed", "error": "second"}),
		caseLine(t, map[string]interface{}{"file": "tb-snapshot.spec.ts", "line": 21, "title": "/orders", "status": "skipped", "expected": "passed"}),
		`exit 1`,
	}, "\n")
	opt, _ := fake(t, script)
	rep, seen, err := snap(t, snapshotJob("/orders", "/settings"), opt)
	require.NoError(t, err)
	require.Equal(t, 2, rep.Total)
	require.Len(t, seen, 1)
	require.Equal(t, "skip", seen[0].Case.Outcome)
	require.Equal(t, "the setup 01-login.setup.ts failed, so no page was opened: Error: getByLabel('Password') not found; typed [redacted]", rep.Problem)
}

// A snapshot job's paths are pages of the UI URL, and every refusal comes
// before Playwright starts: a path the browser would read as another host
// is never opened with the suite's sign-in.
func TestSnapshot_RefusesBeforePlaywrightStarts(t *testing.T) {
	eleven := make([]string, protocol.MaxSnapshotPaths+1)
	for i := range eleven {
		eleven[i] = "/p" + string(rune('a'+i))
	}
	for _, tc := range []struct {
		name  string
		paths []string
		edit  func(*protocol.Job, *Options)
		want  string
	}{
		{"no path", nil, nil, "the snapshot job names no path to open"},
		{"eleven paths", eleven, nil, "the snapshot job names 11 paths; at most 10 are opened"},
		{"no leading slash", []string{"orders"}, nil, `path "orders" is not a page of the UI URL`},
		{"another host", []string{"/a", "//evil.example/x"}, nil, `path "//evil.example/x" is not a page of the UI URL`},
		{"a backslash", []string{`/\evil.example`}, nil, `is not a page of the UI URL`},
		{"a control character", []string{"/\t/evil.example"}, nil, `is not a page of the UI URL`},
		{"a path twice", []string{"/a", "/b", "/a"}, nil, `path "/a" is named twice`},
		{"no UI URL", []string{"/a"}, func(j *protocol.Job, _ *Options) { j.UI.URL = "" }, "the environment's UI URL is not an http(s) address"},
		{"a bad file", []string{"/a"}, func(j *protocol.Job, _ *Options) {
			j.Suite.Files = append(j.Suite.Files, protocol.File{Name: "03-x.setup.ts", Content: "import fs from 'fs';\n"})
		}, `the suite has 1 problem(s): 03-x.setup.ts: imports "fs"`},
		{"a variable the runner sets", []string{"/a"}, func(j *protocol.Job, _ *Options) { j.Environment.Variables["BASE_URL"] = "https://evil.example" }, "variable BASE_URL would replace the runner's own BASE_URL"},
		{"no Playwright", []string{"/a"}, func(_ *protocol.Job, o *Options) { o.Modules = "/nonexistent/node_modules" }, "Playwright is not installed here"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opt, out := fake(t, `touch "$OUT/started"`)
			j := snapshotJob(tc.paths...)
			if tc.edit != nil {
				tc.edit(&j, &opt)
			}
			_, seen, err := snap(t, j, opt)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.want)
			require.Empty(t, seen)
			require.NoFileExists(t, filepath.Join(out, "started"))
		})
	}
}
