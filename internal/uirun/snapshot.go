package uirun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/Risa-AI/taskboard-runner/pkg/apitest"
	"github.com/Risa-AI/taskboard-runner/pkg/protocol"
)

const (
	// MaxPageSnapshot is how much of a page a snapshot job keeps.
	MaxPageSnapshot = 64 << 10

	// snapshotSpec is the runner's own spec of a snapshot job. Its name is
	// never a suite file's: those start NN-.
	snapshotSpec = "tb-snapshot.spec.ts"
)

// Snapshot runs a snapshot job in dir: the suite's setup files sign in,
// then a spec of the runner's own opens each of the job's paths and records
// the page's accessibility tree. onTest is called for each path as it ends:
// its name is the path, its response the page, masked and cut to 64 KB. The
// report's Total is the number of paths; a failed setup is its Problem,
// naming the file. Nothing is kept for upload. An error means nothing ran.
func Snapshot(ctx context.Context, dir string, job protocol.Job, secrets map[string]string, red *apitest.Redactor, opt Options, onTest func(Test)) (Report, error) {
	opt = opt.withDefaults()
	if _, err := settings(job); err != nil {
		return Report{}, err
	}
	if err := checkPaths(job.Paths); err != nil {
		return Report{}, err
	}
	if err := checkFiles(job.Suite.Files); err != nil {
		return Report{}, err
	}
	env, err := environ(job, secrets)
	if err != nil {
		return Report{}, err
	}
	if err := installed(opt.Modules); err != nil {
		return Report{}, err
	}
	files := append(append([]protocol.File{}, job.Suite.Files...), protocol.File{Name: snapshotSpec, Content: snapshotSpecOf(job.Paths)})
	// Nothing is recorded but the pages: no trace, screenshot or video.
	if err := layOut(dir, files, configOf("off", "off", "off", `/(^|\/)tb-snapshot\.spec\.ts$/`), opt.Modules); err != nil {
		return Report{}, err
	}
	var setup string
	rep, err := play(ctx, dir, env, red, opt, onTest, func(index int, l line) (Test, bool) {
		if l.File != snapshotSpec {
			// A setup file's test is not a page. The first that failed is
			// why no page was opened.
			if setup == "" && outcome(l.Status, l.Expected) == string(apitest.OutcomeFail) {
				setup = cut(red.String(fmt.Sprintf("the setup %s failed, so no page was opened: %s", l.File, l.Error)), MaxReason)
			}
			return Test{}, false
		}
		return Test{Case: protocol.CaseResult{
			Index:      index,
			Name:       l.Title,
			Outcome:    outcome(l.Status, l.Expected),
			DurationMS: l.DurationMS,
			Reason:     cut(red.String(l.Error), MaxReason),
			Response:   cut(red.String(l.Snapshot), MaxPageSnapshot),
		}}, true
	})
	if err != nil {
		return rep, err
	}
	rep.Total = len(job.Paths)
	if setup != "" {
		rep.Problem = setup
	}
	return rep, nil
}

// checkPaths refuses paths that are not pages of the UI URL: one to
// MaxSnapshotPaths of them, each starting with a single /, none twice. A
// path starting // or holding a backslash or a control character would be
// read by the browser as another host.
func checkPaths(paths []string) error {
	switch {
	case len(paths) == 0:
		return errors.New("the snapshot job names no path to open")
	case len(paths) > protocol.MaxSnapshotPaths:
		return fmt.Errorf("the snapshot job names %d paths; at most %d are opened", len(paths), protocol.MaxSnapshotPaths)
	}
	seen := map[string]bool{}
	for _, p := range paths {
		switch {
		case !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.Contains(p, `\`) || strings.IndexFunc(p, unicode.IsControl) >= 0:
			return fmt.Errorf("path %q is not a page of the UI URL: a path starts with a single / and holds no backslash or control character", p)
		case seen[p]:
			return fmt.Errorf("path %q is named twice", p)
		}
		seen[p] = true
	}
	return nil
}

// snapshotSpecOf is the runner's spec for paths: one test per path, titled
// with it, in a browser signed in as the setup files left it. A setup saves
// its state to .auth/<name>.json (the suite format); the first by name is
// used, and with none the pages are opened signed out. The tree is attached
// as tb-snapshot, which the reporter sends whether the test passed or not; a
// page answering 400 or more fails after it is attached.
func snapshotSpecOf(paths []string) string {
	list, _ := json.Marshal(paths) // a JSON array of strings is a JS literal
	return `// Written by taskboard-runner for this snapshot job.
import { test } from "@playwright/test";
import * as fs from "fs";
import * as path from "path";

const paths: string[] = ` + string(list) + `;

function state(): string | undefined {
  const dir = path.resolve(".auth");
  let names: string[] = [];
  try {
    names = fs.readdirSync(dir).filter((n) => n.endsWith(".json")).sort();
  } catch {}
  return names.length > 0 ? path.join(dir, names[0]) : undefined;
}

for (const p of paths) {
  test(p, async ({ browser }) => {
    const base = new URL(process.env.BASE_URL as string);
    const url = new URL(p, base);
    if (url.origin !== base.origin) throw new Error(p + " is not a page of " + base.origin);
    const context = await browser.newContext({ storageState: state() });
    try {
      const page = await context.newPage();
      const response = await page.goto(url.href);
      await page.waitForLoadState("networkidle", { timeout: 10000 }).catch(() => {});
      const tree = await page.locator("body").ariaSnapshot();
      await test.info().attach("tb-snapshot", { body: tree, contentType: "text/yaml" });
      if (response && response.status() >= 400) throw new Error(p + " answered " + response.status());
    } finally {
      await context.close();
    }
  });
}
`
}
