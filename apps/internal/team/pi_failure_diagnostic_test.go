package team

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const piNewSessionWarning = "Warning: No project session found with id 'a51c7a29-5285-43a6-a362-94ac50a29bde'; creating a new session with that id."
const piCertificateFailure = "Connection error.: self-signed certificate in certificate chain (SELF_SIGNED_CERT_IN_CHAIN)"

func TestPiModelCallCause(t *testing.T) {
	tm := &team{dir: t.TempDir()}
	detail := strings.Repeat("retry ", 18) + piCertificateFailure
	missing := "Warning: No project session found with id 'a51c7a29-5285-43a6-a362-94ac50a29bde'"
	cases := []struct {
		name, cli, status, stderr, want string
	}{
		{"real error", "pi", "exit status 1", piNewSessionWarning + "\n" + detail, "pi: exit status 1 " + detail},
		{"warning only with killed status", "pi", "signal: killed", piNewSessionWarning + "\r\n", "pi: signal: killed"},
		{"genuine missing session", "pi", "exit status 1", missing, "pi: exit status 1 " + missing},
		{"additional text on the same line", "pi", "exit status 1", piNewSessionWarning + " Session creation failed.", "pi: exit status 1 " + piNewSessionWarning + " Session creation failed."},
		{"other CLI", "other", "exit status 1", piNewSessionWarning, "other: exit status 1 " + piNewSessionWarning},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argv := []string{tc.cli}
			err := classifyCommandFailure(argv, argv, errors.New(tc.status), []byte(tc.stderr), "")
			if got := tm.modelCallCause(err); got != tc.want {
				t.Fatalf("model call cause = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPiWorkerFailureSummaryKeepsRawStderr(t *testing.T) {
	repo, bin, dir := waitFixture(t)
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"implement"}]}}`,
	})
	stderr := piNewSessionWarning + "\n" + piCertificateFailure + "\n"
	worker := failingStderrModel(t, bin, "pi", stderr)
	job := baseJob(repo)
	job.Base = headSHA(t, repo)
	job.Branch = "clickvibe/pi-worker-failure"
	models := protocol.Models{Lead: lead, Worker: worker, Reviewer: []string{"true"}, TimeoutSeconds: 30}
	journal := &launchRecorder{}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	res, err := Run(ctx, job, models, dir, &memSink{repo: repo}, withLaunchJournalForTest(journal))
	if err != nil || res.Status != "wait" || res.Wait == nil {
		t.Fatalf("expected worker failure to wait for the model service, got %+v, %v", res, err)
	}
	records := journal.forMember("dev")
	if len(records) != 1 || records[0].RawStderr != stderr {
		t.Fatalf("expected one Worker record with verbatim stderr %q, got %+v", stderr, records)
	}
	for _, cause := range []string{res.Summary, res.Wait.Reason, records[0].Cause} {
		if !strings.Contains(cause, piCertificateFailure) || strings.Contains(cause, "No project session found") {
			t.Fatalf("expected the certificate failure in the diagnostic, got %q", cause)
		}
	}
}
