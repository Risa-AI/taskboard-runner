// Package protocol is what the runner and taskboard exchange over
// /v1/runner/*: one definition, imported by both, so the two sides cannot
// drift apart. docs/protocol.md describes every call and its answers.
//
// Every request carries the fleet's token in TokenHeader and the protocol
// version in VersionHeader. Every answer with a body is wrapped in an
// Envelope, taskboard's usual response shape.
package protocol

import "github.com/Risa-AI/taskboard-runner/pkg/apitest"

// ProtocolVersion is the version of this protocol the runner speaks. It
// changes only when a change would break the other side; taskboard answers
// 426 to a version it no longer speaks.
const ProtocolVersion = 1

const (
	// BasePath is where taskboard serves the protocol.
	BasePath = "/v1/runner"
	// TokenHeader carries the fleet token, shown once at registration.
	TokenHeader = "X-Fleet-Token"
	// VersionHeader carries ProtocolVersion on every call.
	VersionHeader = "X-Runner-Protocol"
)

// Error codes in an Envelope's error, beside taskboard's own
// (UNAUTHORIZED, NOT_FOUND, CONFLICT, VALIDATION_ERROR).
const (
	// CodeProtocolTooOld answers 426: the runner must be updated. The
	// message names the oldest runner version taskboard accepts.
	CodeProtocolTooOld = "PROTOCOL_TOO_OLD"
)

// Envelope is the body of every answer that has one.
type Envelope[T any] struct {
	Success bool   `json:"success"`
	Data    T      `json:"data,omitempty"`
	Error   *Error `json:"error,omitempty"`
}

// Error says why a call was refused, in words a person acts on.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// EnvironmentsReport is PUT /environments: which secrets this fleet holds
// for each environment. Names only, never a value.
type EnvironmentsReport []Environment

// Environment is one environment of the runner's environments file.
type Environment struct {
	Name    string   `json:"name"`
	Secrets []string `json:"secrets"`
}

// Heartbeat is POST /heartbeat, sent every 30 seconds.
type Heartbeat struct {
	// Version is the runner's release, e.g. "v0.3.0", so the fleet's page can
	// say when it is behind.
	Version   string `json:"version"`
	SlotsFree int    `json:"slots_free"`
	// Capabilities is the work this runner can do: CapabilityAPI, plus
	// CapabilityUI when it has a working Playwright. A runner before v0.2.0
	// sends none, and taskboard reads that as ["api"].
	Capabilities []string `json:"capabilities,omitempty"`
}

// Capabilities a runner reports on its heartbeat. taskboard offers ui and
// snapshot jobs only to a fleet that reported CapabilityUI.
const (
	CapabilityAPI = "api"
	CapabilityUI  = "ui"
)

// HeartbeatAnswer is the answer to a Heartbeat: the runs this fleet holds
// that were cancelled, which it stops.
type HeartbeatAnswer struct {
	RunsToCancel []string `json:"runs_to_cancel"`
}

// Job is the answer to POST /claim: one run to execute. It holds no
// secret; the runner adds the environment's secrets from its own file.
type Job struct {
	RunID string `json:"run_id"`
	// Kind is what the run executes: KindAPI, KindUI or KindSnapshot. A
	// taskboard before UI tests sends none; read it through EffectiveKind.
	Kind        string         `json:"kind,omitempty"`
	Suite       Suite          `json:"suite"`
	Environment JobEnvironment `json:"environment"`
	// UI is set for a ui or snapshot job: where the browser goes, and what
	// it may keep.
	UI *JobUI `json:"ui,omitempty"`
	// Paths are the pages a snapshot job opens, at most MaxSnapshotPaths,
	// each relative to UI.URL.
	Paths []string `json:"paths,omitempty"`
	// TimeoutS is how long the whole run may take, in seconds.
	TimeoutS int `json:"timeout_s"`
	// LeaseS is how long the run may go without a call about it before
	// taskboard fails it as silent, in seconds. Posting cases extends it.
	LeaseS int `json:"lease_s"`
}

// Job kinds.
const (
	// KindAPI runs the suite's YAML scenario files with pkg/apitest.
	KindAPI = "api"
	// KindUI runs the suite's Playwright specs against Job.UI.URL.
	KindUI = "ui"
	// KindSnapshot runs the suite's setup specs, then opens each of
	// Job.Paths and returns its accessibility tree, one case per path.
	KindSnapshot = "snapshot"
)

// MaxSnapshotPaths is the most pages one snapshot job opens.
const MaxSnapshotPaths = 10

// EffectiveKind is the job's kind, with none read as KindAPI: the only kind
// there was before the field existed.
func (j Job) EffectiveKind() string {
	if j.Kind == "" {
		return KindAPI
	}
	return j.Kind
}

// JobUI is what a ui or snapshot job needs beyond an API job.
type JobUI struct {
	// URL is the environment's frontend: Playwright's baseURL, and BASE_URL
	// to a spec. The environment's BaseURL stays the API, API_URL to a spec.
	URL string `json:"url"`
	// Traces says whether Playwright records a trace. A trace holds what was
	// typed, a password included, so it is off unless the environment asks.
	Traces bool `json:"traces"`
	// Artifacts is ArtifactsOnFailure or ArtifactsOff.
	Artifacts string `json:"artifacts"`
}

// What a ui job keeps of a failed test.
const (
	// ArtifactsOnFailure keeps a failed test's screenshot and video.
	ArtifactsOnFailure = "failure"
	// ArtifactsOff keeps no screenshot and no video.
	ArtifactsOff = "off"
)

// Suite is the pinned suite version a run executes.
type Suite struct {
	Files    []File        `json:"files"`
	Seeds    apitest.Seeds `json:"seeds"`
	Fixtures []Fixture     `json:"fixtures"`
}

// File is one file of the suite: for an api job a scenario file, as its
// YAML text, which the runner parses with apitest.Parse; for a ui or
// snapshot job a spec, setup or helper file, as its TypeScript text.
type File struct {
	Name    string `json:"name"`
	Content string `json:"content"`
}

// Fixture is a file a case uploads ("@fixtures/proof.png"). URL is a
// short-lived download link; the runner fetches it into the run's own
// directory and deletes it when the run ends.
type Fixture struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// JobEnvironment is the environment a run is for, as taskboard holds it:
// its base URL and plain variables. Secrets are the runner's.
type JobEnvironment struct {
	Name      string            `json:"name"`
	BaseURL   string            `json:"base_url"`
	Variables map[string]string `json:"variables"`
}

// CaseResult is one case's outcome, posted to POST /runs/:id/cases as it
// finishes. Request and Response are already masked and cut to 2 KB. A ui
// case leaves Method, Path, Status and Request empty, and its Response is
// the page's accessibility snapshot when it failed, cut to 16 KB; a
// snapshot case's Response is the page's, cut to 64 KB. Outcome is one of
// apitest's outcomes, ok, skip or fail, for every kind.
type CaseResult struct {
	Index      int    `json:"index"`
	File       string `json:"file"`
	Line       int    `json:"line"`
	Name       string `json:"name"`
	Method     string `json:"method"`
	Path       string `json:"path"`
	Status     int    `json:"status"`
	Outcome    string `json:"outcome"`
	DurationMS int64  `json:"duration_ms"`
	Reason     string `json:"reason"`
	Request    string `json:"request"`
	Response   string `json:"response"`
}

// Summary is a whole run's count. Verdict is one of apitest's verdicts:
// passed, passed_with_skips, failed or refused.
type Summary struct {
	Verdict string `json:"verdict"`
	Total   int    `json:"total"`
	OK      int    `json:"ok"`
	Skipped int    `json:"skipped"`
	Failed  int    `json:"failed"`
	NotRun  int    `json:"not_run"`
}

// Complete is POST /runs/:id/complete, the run's last call. Error says why
// a run could not run at all (a missing secret, an unreachable target),
// masked like everything else.
type Complete struct {
	Summary Summary `json:"summary"`
	Error   string  `json:"error,omitempty"`
}

// Artifact kinds, sent with POST /runs/:id/artifacts.
const (
	ArtifactScreenshot = "screenshot"
	ArtifactVideo      = "video"
	ArtifactTrace      = "trace"
)

// The multipart fields of POST /runs/:id/artifacts, which carries one file
// of one case.
const (
	// ArtifactFieldIndex is the case's index, as posted with its result.
	ArtifactFieldIndex = "index"
	// ArtifactFieldKind is one of the artifact kinds.
	ArtifactFieldKind = "kind"
	// ArtifactFieldFile is the file itself, with its name and content type.
	ArtifactFieldFile = "file"
)

// Caps on what a run uploads. The runner does not send a file past them,
// and says so in its case's reason; taskboard refuses one with 413.
const (
	MaxScreenshotBytes  = 5 << 20
	MaxVideoBytes       = 50 << 20
	MaxTraceBytes       = 50 << 20
	MaxRunArtifactBytes = 100 << 20
)

// ArtifactLimit is the largest file of an artifact kind, and false for a
// kind that is not one.
func ArtifactLimit(kind string) (int64, bool) {
	switch kind {
	case ArtifactScreenshot:
		return MaxScreenshotBytes, true
	case ArtifactVideo:
		return MaxVideoBytes, true
	case ArtifactTrace:
		return MaxTraceBytes, true
	}
	return 0, false
}
