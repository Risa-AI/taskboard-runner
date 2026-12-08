package fleet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Risa-AI/taskboard-runner/internal/environments"
	"github.com/Risa-AI/taskboard-runner/internal/uirun"
	"github.com/Risa-AI/taskboard-runner/pkg/apitest"
	"github.com/Risa-AI/taskboard-runner/pkg/protocol"
)

// executeUI runs a ui or snapshot job in dir: each test (each page, for a
// snapshot) is posted as it ends, then the files its failures left, then the
// run. Nothing it posts holds a secret: every case is masked first. A file
// is sent as Playwright wrote it.
func (f *fleet) executeUI(ctx context.Context, cancel context.CancelCauseFunc, job protocol.Job, dir string, limit time.Duration) {
	secrets, why := f.secretsOf(job.Environment.Name)
	if why != "" {
		f.complete(ctx, job.RunID, refused(0, why))
		return
	}
	values := make([]string, 0, len(secrets))
	for _, v := range secrets {
		values = append(values, v)
	}
	red := apitest.NewRedactor(values)

	var (
		mu     sync.Mutex
		posted []apitest.Result
		files  []uirun.Artifact
		last   = time.Now()
	)
	alive := make(chan struct{})
	go f.keepAlive(ctx, cancel, job.RunID, &mu, &last, alive)
	run := uirun.Run
	if job.EffectiveKind() == protocol.KindSnapshot {
		run = uirun.Snapshot
	}
	report, err := run(ctx, dir, job, secrets, red, f.cfg.UI, func(t uirun.Test) {
		if ctx.Err() != nil {
			return
		}
		ok := f.stored(ctx, cancel, job.RunID, t.Case.Index, f.postCase(ctx, job.RunID, t.Case))
		mu.Lock()
		defer mu.Unlock()
		last = time.Now()
		if ok {
			posted = append(posted, apitest.Result{Index: t.Case.Index, Outcome: apitest.Outcome(t.Case.Outcome), DurationMS: t.Case.DurationMS})
			files = append(files, t.Artifacts...)
		}
	})
	close(alive)
	if err != nil {
		f.complete(ctx, job.RunID, refused(0, red.String(err.Error())))
		return
	}
	if f.ended(ctx, job.RunID, report.Total, posted, limit) {
		return
	}
	f.upload(ctx, cancel, job.RunID, files)
	if f.ended(ctx, job.RunID, report.Total, posted, limit) {
		return
	}
	c := protocol.Complete{Summary: summaryOf(apitest.Summarize(report.Total, posted, apitest.Build{State: apitest.BuildNotChecked}))}
	if report.Problem != "" && c.Summary.Failed == 0 {
		// Playwright failed outside any test, or a snapshot's setup failed:
		// the run did not pass.
		c.Summary.Verdict = string(apitest.VerdictFailed)
		c.Error = report.Problem
	}
	f.complete(ctx, job.RunID, c)
}

// secretsOf reads an environment's secrets from the runner's file, for one
// run, or says why it cannot.
func (f *fleet) secretsOf(env string) (map[string]string, string) {
	file, err := environments.Load(f.cfg.Environments)
	if err != nil {
		return nil, err.Error()
	}
	if _, err := file.Names(env); err != nil {
		return nil, fmt.Sprintf("this fleet holds no secrets for environment %q; add it to the environments file", env)
	}
	secrets, err := file.Secrets(env)
	if err != nil {
		return nil, err.Error()
	}
	return secrets, ""
}

// keepAlive posts an empty list of cases whenever the run has posted
// nothing for KeepAlive: it stores nothing and extends the run's lease, so
// one long test is not taken for a runner gone silent.
func (f *fleet) keepAlive(ctx context.Context, cancel context.CancelCauseFunc, runID string, mu *sync.Mutex, last *time.Time, done <-chan struct{}) {
	t := time.NewTicker(f.cfg.KeepAlive / 4)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-t.C:
		}
		mu.Lock()
		quiet := time.Since(*last) >= f.cfg.KeepAlive
		mu.Unlock()
		if !quiet {
			continue
		}
		_, err := f.api.call(ctx, http.MethodPost, "/runs/"+url.PathEscape(runID)+"/cases", []protocol.CaseResult{}, nil)
		if f.stored(ctx, cancel, runID, -1, err) {
			mu.Lock()
			*last = time.Now()
			mu.Unlock()
		}
	}
}

// upload sends each kept file of the run, one call each. A file taskboard
// refuses is logged and skipped; a run that ended stops the sending.
func (f *fleet) upload(ctx context.Context, cancel context.CancelCauseFunc, runID string, files []uirun.Artifact) {
	for _, a := range files {
		if ctx.Err() != nil {
			return
		}
		contentType, body, err := artifactBody(a)
		if err != nil {
			f.logf("run %s: the %s of case %d was not sent: %v", runID, a.Kind, a.Index, err)
			continue
		}
		_, err = f.api.send(ctx, f.api.upload, http.MethodPost, "/runs/"+url.PathEscape(runID)+"/artifacts", contentType, body, nil)
		var ref *Refusal
		switch {
		case err == nil:
		case fatal(err):
			f.halt(err)
			cancel(err)
			return
		case errors.As(err, &ref) && (ref.Status == http.StatusNotFound || ref.Status == http.StatusConflict):
			cancel(errEnded)
			return
		case ctx.Err() == nil:
			f.logf("run %s: the %s of case %d was not stored: %v", runID, a.Kind, a.Index, err)
		}
	}
}

var quoted = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// artifactBody is the multipart body of one file's upload: the case's
// index, the file's kind and the file itself.
func artifactBody(a uirun.Artifact) (string, []byte, error) {
	data, err := os.ReadFile(a.Path)
	if err != nil {
		return "", nil, err
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if err := w.WriteField(protocol.ArtifactFieldIndex, strconv.Itoa(a.Index)); err != nil {
		return "", nil, err
	}
	if err := w.WriteField(protocol.ArtifactFieldKind, a.Kind); err != nil {
		return "", nil, err
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, protocol.ArtifactFieldFile, quoted.Replace(filepath.Base(a.Path))))
	contentType := a.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	h.Set("Content-Type", contentType)
	part, err := w.CreatePart(h)
	if err != nil {
		return "", nil, err
	}
	if _, err := part.Write(data); err != nil {
		return "", nil, err
	}
	if err := w.Close(); err != nil {
		return "", nil, err
	}
	return w.FormDataContentType(), buf.Bytes(), nil
}
