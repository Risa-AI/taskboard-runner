// taskboard-runner's Playwright reporter: one line per finished test, which
// the runner reads as it arrives (internal/uirun) and posts as a case. The
// runner writes this file into each run's directory, so a suite cannot
// replace it.
//
// Every line is a prefix and JSON:
//   @@tb-begin {"total": N}          once, before any test runs;
//   @@tb-case {...}                  per finished test: file, line, title
//                                    (describe › test), status and expected
//                                    (Playwright's), duration_ms, error,
//                                    snapshot, attachments [{name, path,
//                                    content_type}];
//   @@tb-error {"message": "..."}    an error outside any test (a spec that
//                                    does not compile, a bad import).
// snapshot is the page's accessibility tree when the test failed, as
// Playwright wrote it into the test's error-context.md; for the runner's own
// spec of a snapshot job it is the tree that spec attached as tb-snapshot,
// whatever the outcome. The runner masks everything before it leaves the
// host.
const fs = require("fs");
const path = require("path");

// Colour codes: Playwright colours an error's diff even when stdout is not a
// terminal.
const ANSI = /\u001b\[[0-9;]*m/g;
const KEPT = new Set(["screenshot", "video", "trace"]);

function write(prefix, value) {
  process.stdout.write(prefix + " " + JSON.stringify(value) + "\n");
}

function titleOf(test) {
  const parts = [test.title];
  for (let s = test.parent; s && s.type === "describe"; s = s.parent) parts.unshift(s.title);
  return parts.join(" › ");
}

function messageOf(error) {
  return error ? String(error.message || error.value || "").replace(ANSI, "") : "";
}

function snapshotOf(test, result) {
  const own = result.attachments.find((x) => x.name === "tb-snapshot" && x.body);
  if (own) return own.body.toString("utf8");
  if (result.status === test.expectedStatus) return "";
  const a = result.attachments.find((x) => x.name === "error-context" && x.path);
  if (!a) return "";
  let text;
  try {
    text = fs.readFileSync(a.path, "utf8");
  } catch {
    return "";
  }
  // The tree is the file's one yaml block: Playwright 1.59 heads it "# Page
  // snapshot", 1.63 sets it under the error with no heading.
  const m = /```yaml\n([\s\S]*?)\n```/.exec(text);
  return m ? m[1] : "";
}

class Reporter {
  // Ours alone: with no reporter claiming stdout Playwright adds its own,
  // whose marks would land on the front of these lines.
  printsToStdio() {
    return true;
  }

  onBegin(config, suite) {
    write("@@tb-begin", { total: suite.allTests().length });
  }

  onTestEnd(test, result) {
    write("@@tb-case", {
      file: path.basename(test.location.file),
      line: test.location.line,
      title: titleOf(test),
      status: result.status,
      expected: test.expectedStatus,
      duration_ms: result.duration,
      error: messageOf(result.error),
      snapshot: snapshotOf(test, result),
      attachments: result.attachments
        .filter((a) => KEPT.has(a.name) && a.path)
        .map((a) => ({ name: a.name, path: a.path, content_type: a.contentType })),
    });
  }

  onError(error) {
    write("@@tb-error", { message: messageOf(error) });
  }
}

module.exports = Reporter;
