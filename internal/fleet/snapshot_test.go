//go:build unix

package fleet

import (
	"strings"
	"testing"

	"github.com/Risa-AI/taskboard-runner/pkg/protocol"
	"github.com/stretchr/testify/require"
)

func snapshotJob(id string, paths ...string) protocol.Job {
	j := uiJob(id)
	j.Kind = protocol.KindSnapshot
	j.Suite.Files = j.Suite.Files[:1] // the setup alone, as taskboard sends it
	j.Paths = paths
	return j
}

// A snapshot run posts one case per path as it ends, masked, never the
// setup's own tests and never a file, then completes counting the paths.
func TestRun_ASnapshotRunPostsEachPageThenCompletes(t *testing.T) {
	opt, _ := fakePlaywright(t, strings.Join([]string{
		`test -f tb-snapshot.spec.ts || exit 3`,
		`echo '@@tb-begin {"total":3}'`,
		`echo '@@tb-case {"file":"01-login.setup.ts","line":2,"title":"sign in","status":"passed","expected":"passed"}'`,
		`echo '@@tb-case {"file":"tb-snapshot.spec.ts","line":21,"title":"/orders","status":"passed","expected":"passed","duration_ms":700,"snapshot":"- button \"Pay '"$ADMIN_PASSWORD"'\""}'`,
		`echo '@@tb-case {"file":"tb-snapshot.spec.ts","line":21,"title":"/gone","status":"failed","expected":"passed","error":"Error: /gone answered 404","snapshot":"- heading \"Not found\""}'`,
		`exit 1`,
	}, "\n"))
	tb := newTaskboard(t)
	tb.addJob(snapshotJob("run-s1", "/orders", "/gone"))
	startWith(t, tb, envFile(t, uiEnvs), func(c *Config) { c.UI = opt })
	c := tb.waitDone(t, "run-s1")

	require.Equal(t, protocol.Summary{Verdict: "failed", Total: 2, OK: 1, Failed: 1}, c.Summary)
	require.Empty(t, c.Error)
	tb.mu.Lock()
	defer tb.mu.Unlock()
	require.Equal(t, []string{"cases run-s1", "cases run-s1", "complete run-s1"}, tb.calls)
	got := tb.cases["run-s1"]
	require.Len(t, got, 2)
	require.Equal(t, "/orders", got[0].Name)
	require.Equal(t, "ok", got[0].Outcome)
	require.Equal(t, `- button "Pay [redacted]"`, got[0].Response)
	require.Equal(t, "/gone", got[1].Name)
	require.Equal(t, "fail", got[1].Outcome)
	require.Equal(t, `- heading "Not found"`, got[1].Response)
	for _, b := range tb.bodies {
		require.NotContains(t, b, fileSecret)
	}
	require.Empty(t, tb.artifacts["run-s1"])
}

// A setup that fails fails the run naming the setup file, masked; the pages
// it never opened are not run.
func TestRun_ASnapshotRunWhoseSetupFailsFails(t *testing.T) {
	opt, _ := fakePlaywright(t, strings.Join([]string{
		`echo '@@tb-begin {"total":2}'`,
		`echo '@@tb-case {"file":"01-login.setup.ts","line":2,"title":"sign in","status":"failed","expected":"passed","error":"Error: typed '"$ADMIN_PASSWORD"' and stayed on /login"}'`,
		`exit 1`,
	}, "\n"))
	tb := newTaskboard(t)
	tb.addJob(snapshotJob("run-s2", "/orders"))
	startWith(t, tb, envFile(t, uiEnvs), func(c *Config) { c.UI = opt })
	c := tb.waitDone(t, "run-s2")

	require.Equal(t, protocol.Summary{Verdict: "failed", Total: 1, NotRun: 1}, c.Summary)
	require.Equal(t, "the setup 01-login.setup.ts failed, so no page was opened: Error: typed [redacted] and stayed on /login", c.Error)
	tb.mu.Lock()
	defer tb.mu.Unlock()
	require.Empty(t, tb.cases["run-s2"])
}

// A snapshot job the runner cannot open is refused, saying why, before
// Playwright starts.
func TestRun_ASnapshotRunWithABadPathIsRefused(t *testing.T) {
	opt, _ := fakePlaywright(t, `exit 3`)
	tb := newTaskboard(t)
	tb.addJob(snapshotJob("run-s3", "//evil.example/"))
	startWith(t, tb, envFile(t, uiEnvs), func(c *Config) { c.UI = opt })
	c := tb.waitDone(t, "run-s3")
	require.Equal(t, "refused", c.Summary.Verdict)
	require.Contains(t, c.Error, `path "//evil.example/" is not a page of the UI URL`)
}
