package mergequeue

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

func TestCheckOutputWritesAndClippedCredentials(t *testing.T) {
	const failure = "error: unresolved dependency"
	var tail checkOutput
	write := func(s string) {
		t.Helper()
		if n, err := tail.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("Write returned %d/%d, %v", n, len(s), err)
		}
	}
	write("old message\n")
	write("Authorization: Bearer " + strings.Repeat("sensitive-fragment", checkOutputLimit))
	if got := tail.completeLines(); got != "" {
		t.Fatal("retained a credential fragment from an oversized line")
	}
	write("\n" + failure + "\n")
	if got := tail.completeLines(); got != failure+"\n" {
		t.Fatalf("tail lacks the full last line: %q", got)
	}

	tail = checkOutput{}
	write("-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("AAAAAAAAAAAAAAAAAAAA\n", checkOutputLimit) +
		"BBBBBBBBBBBBBBBBBBBB\n-----END PRIVATE KEY-----\n" + failure)
	if got := strings.TrimSpace(tail.completeLines()); got != failure {
		t.Fatalf("clipped private key leaked or tail was lost: len=%d", len(got))
	}
}

func TestCheckFailureSanitizesAndBoundsDiagnostic(t *testing.T) {
	t.Setenv("BUILD_PASSWORD", "known-environment-value")
	t.Setenv("GIT_CONFIG_VALUE_0", "Authorization: Bearer known-header-value")
	candidate := &Candidate{
		Dir: t.TempDir(), Head: strings.Repeat("a", 40), branch: "refs/heads/dev",
		remote: "https://remote-user:remote%3Apassword@fixture.test/path?api_key=remote-query-value",
	}
	command := `
	i=0
	while [ "$i" -lt 1200 ]; do
		printf 'Bearer x\n'
		i=$((i+1))
	done
	printf 'Authorization: Bea\000rer custom-bearer-value\n'
	printf 'https://other-user:other-password@fixture.test/path\n'
	printf 'SCRIPT_SECRET=whole secret with spaces\n'
	printf 'SCALAR_PASS\000WORD=control-obscured-value\n'
	printf 'known-environ\033[31mment-value\033[0m\n'
	printf 'from env: %s\n' "$BUILD_PASSWORD"
	printf 'known-header-value remote-user remote:password remote%3Apassword remote-query-value\n'
	printf 'error: assertion failed \033\000\r still useful\n'
	printf 'FAIL\nteardown complete\n'
	exit 18`
	err := (Git{}).Check(t.Context(), candidate, command)
	var failure *checkFailure
	if !errors.Is(err, ErrCheckFailed) || !errors.As(err, &failure) {
		t.Fatalf("wrong error classification: %v", err)
	}
	for _, secret := range []string{"custom-bearer-value", "other-user", "other-password", "whole secret",
		"with spaces", "control-obscured-value", "known-environment-value", "known-header-value", "remote-user", "remote:password",
		"remote%3Apassword", "remote-query-value"} {
		if strings.Contains(failure.tail, secret) || strings.Contains(err.Error(), secret) {
			t.Errorf("disclosed %q", secret)
		}
	}
	if len(failure.tail) != checkOutputLimit || !utf8.ValidString(failure.tail) || len(failure.summary) > checkSummaryLimit {
		t.Errorf("invalid diagnostic lengths %d and %d", len(failure.tail), len(failure.summary))
	}
	for _, output := range []string{failure.tail, failure.summary} {
		if strings.ContainsFunc(output, func(r rune) bool { return r != '\n' && unicode.IsControl(r) }) ||
			!strings.Contains(output, "assertion failed") {
			t.Error("diagnostic lost the actionable line or contains controls")
		}
	}
	if strings.Contains(failure.summary, "\n") {
		t.Error("summary is multiline")
	}
}

func TestCheckFailureEmptyOutputRetainsPhaseAndExit(t *testing.T) {
	candidate := &Candidate{
		Dir: t.TempDir(), Head: strings.Repeat("a", 40), branch: "refs/heads/dev", remote: "/unused",
	}
	err := (Git{}).Check(t.Context(), candidate, "exit 38 # internal command marker")
	var failure *checkFailure
	if !errors.Is(err, ErrCheckFailed) || !errors.As(err, &failure) || failure.tail != "" ||
		!strings.Contains(err.Error(), "integration check failed: command exited with status 38 (no usable output)") ||
		strings.Contains(err.Error(), "internal command marker") {
		t.Fatalf("empty output check failure: %v", err)
	}
}

func TestCheckFailureSummaryTierClassification(t *testing.T) {
	for _, tc := range []struct {
		name, tail string
		wantTier   checkSummaryTier
	}{
		{"empty", "\n \n", checkSummaryNone},
		{"unranked chatter", "starting check\nteardown complete", checkSummaryFallback},
		{"blank and generic failure words", "\nFAIL\n\n", checkSummaryNone},
		{"aggregate status", "FAIL example.test/pkg 0.010s\nteardown complete", checkSummaryRanked},
		{"failure word", "--- FAIL: TestExample (0.00s)\nFAIL", checkSummaryRanked},
		{"assertion pair", "got 0, want 1\nteardown complete", checkSummaryRanked},
		{"source diagnostic", "pkg/util/sort.go:41:7: mismatch", checkSummaryRanked},
		{"explicit error", "fatal: corrupt cache\nteardown complete", checkSummaryRanked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, tier := checkFailureSummaryTier(tc.tail); tier != tc.wantTier {
				t.Fatalf("tier = %v, want %v", tier, tc.wantTier)
			}
		})
	}
}

func TestSelectCheckSummary(t *testing.T) {
	const (
		chatter  = "verbose teardown filler padding lines"
		early    = "stage gate: sample dataset absent"
		ranked   = "error: late ranked blocker"
		exitText = "command exited with status 7"
	)
	for _, tc := range []struct {
		name                 string
		safe, streamTails    string
		overflowed, hasEarly bool
		want                 string
	}{
		{"ranked late cause retains precedence", "\n" + ranked + "\n" + chatter, "", true, true, ranked},
		{"ranked cause even without overflow", "\n" + ranked, "", false, true, ranked},
		{"early record recovered from chatter tail", "\n" + chatter + "\n" + chatter, "", true, true, early},
		{"early record still visible keeps tail selection", "\n" + early + "\n" + chatter, "", true, true, chatter + " (" + exitText + ")"},
		{"early record ignored without overflow", "\n" + chatter, "", false, true, chatter + " (" + exitText + ")"},
		{"withheld tail keeps phase-and-exit phrase", "", "", true, true, ""},
		{"without early record unranked keeps exit context", "\n" + chatter, "", true, false, chatter + " (" + exitText + ")"},
		{"nothing usable stays empty", "", "", false, false, ""},
		{"merged fragment does not outrank early record", chatter + "\nerror: st", chatter + "\n", true, true, early},
	} {
		t.Run(tc.name, func(t *testing.T) {
			earlyText := ""
			if tc.hasEarly {
				earlyText = early
			}
			if got := selectCheckSummary(tc.safe, tc.overflowed, earlyText, exitText, tc.streamTails); got != tc.want {
				t.Fatalf("summary = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCheckEarlyRecordScan(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(e *checkEarlyRecord)
		want  string
	}{
		{"split record completes at its newline", func(e *checkEarlyRecord) {
			e.scan([]byte("stage gate: sample"))
			e.scan([]byte(" dataset absent\n"))
		}, "stage gate: sample dataset absent"},
		{"oversized record keeps scanning for the next one", func(e *checkEarlyRecord) {
			e.scan([]byte(strings.Repeat("x", checkEarlyRecordLimit+1) + "\n"))
			e.scan([]byte("stage gate: sample dataset absent\n"))
		}, "stage gate: sample dataset absent"},
		{"oversized whole record is never clipped", func(e *checkEarlyRecord) {
			e.scan([]byte("head " + strings.Repeat("x", checkEarlyRecordLimit) + "\n"))
			e.scan([]byte("later record\n"))
		}, "later record"},
		{"generic and blank records skipped", func(e *checkEarlyRecord) {
			e.scan([]byte("\nfail\nERROR\nstage gate: sample dataset absent\n"))
		}, "stage gate: sample dataset absent"},
		{"private key begin marker disarms the fallback", func(e *checkEarlyRecord) {
			e.scan([]byte("-----BEGIN PRIVATE KEY-----\nstage gate: sample dataset absent\n"))
		}, ""},
		{"stray end marker disarms the fallback", func(e *checkEarlyRecord) {
			e.scan([]byte("-----END PRIVATE KEY-----\nstage gate: sample dataset absent\n"))
		}, ""},
		{"terminal-obscured marker disarms the fallback", func(e *checkEarlyRecord) {
			e.scan([]byte("-----\x1b[31mBEGIN PRIVATE KEY\x1b[0m-----\nstage gate: sample dataset absent\n"))
		}, ""},
		{"marker after a retained line keeps that line", func(e *checkEarlyRecord) {
			e.scan([]byte("stage gate: sample dataset absent\n-----BEGIN PRIVATE KEY-----\n"))
		}, "stage gate: sample dataset absent"},
		{"trailing partial record not finalized", func(e *checkEarlyRecord) {
			e.scan([]byte("stage gate: sample dataset absent"))
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var e checkEarlyRecord
			tc.write(&e)
			if e.kept != tc.want {
				t.Fatalf("kept = %q, want %q", e.kept, tc.want)
			}
		})
	}
}

func TestCheckRecoversEarlyStderrCauseAfterChatter(t *testing.T) {
	const ( // distinct markers keep this independent of any reviewed fixture text
		cause   = "stage gate: sample dataset absent"
		chatter = "verbose teardown filler padding lines"
	)
	candidate := &Candidate{
		Dir: t.TempDir(), Head: strings.Repeat("a", 40), branch: "refs/heads/dev", remote: "/unused",
	}
	command := fmt.Sprintf("printf '%%s\\n' '%s' >&2; for i in $(seq 600); do printf '%%s\\n' '%s' >&2; done; exit 7", cause, chatter)
	err := (Git{}).Check(t.Context(), candidate, command)
	var failure *checkFailure
	if !errors.Is(err, ErrCheckFailed) || !errors.As(err, &failure) {
		t.Fatalf("expected a classified integration check failure: %v", err)
	}
	if want := ErrCheckFailed.Error() + ": " + cause; err.Error() != want {
		t.Fatalf("summary = %q, want the recovered early cause %q", err.Error(), want)
	}
	if strings.Contains(failure.tail, cause) || strings.Contains(failure.summary, chatter) {
		t.Fatal("early cause was not disjoint from the chatter tail")
	}
	if len(failure.tail) > checkOutputLimit || strings.ContainsAny(failure.summary, "\n\r") {
		t.Fatal("stored tail or summary lost its bounds")
	}
}

func TestCheckEarlyCauseRedactsEnvironmentSecret(t *testing.T) {
	t.Setenv("EARLY_DEPLOY_TOKEN", "early-hush-value")
	candidate := &Candidate{
		Dir: t.TempDir(), Head: strings.Repeat("a", 40), branch: "refs/heads/dev", remote: "/unused",
	}
	command := fmt.Sprintf(`printf '%%s\n' 'stage gate: token early-hush-value rejected' >&2
for i in $(seq 600); do printf '%%s\n' '%s' >&2; done
exit 7`, "verbose teardown filler padding lines")
	err := (Git{}).Check(t.Context(), candidate, command)
	var failure *checkFailure
	if !errors.Is(err, ErrCheckFailed) || !errors.As(err, &failure) {
		t.Fatalf("expected a classified integration check failure: %v", err)
	}
	for _, view := range []string{err.Error(), failure.summary, failure.tail} {
		if strings.Contains(view, "early-hush-value") {
			t.Errorf("recovered cause disclosed the environment secret: %q", view)
		}
	}
	if !strings.Contains(failure.summary, "stage gate") || !strings.Contains(failure.summary, "[REDACTED]") || !strings.Contains(failure.summary, "rejected") {
		t.Fatalf("recovered cause lost its redacted context: %q", failure.summary)
	}
}

func TestCheckStreamFramingKeepsPartialStdoutOutOfCause(t *testing.T) {
	const ( // the stdout fragment is a partial record: no newline ever completes it
		cause          = "stage gate: sample dataset absent"
		chatter        = "verbose teardown filler padding lines"
		stdoutFragment = "error: st"
	)
	candidate := &Candidate{
		Dir: t.TempDir(), Head: strings.Repeat("a", 40), branch: "refs/heads/dev", remote: "/unused",
	}
	command := fmt.Sprintf(`printf '%%s' '%s'
printf '%%s\n' '%s' >&2
for i in $(seq 600); do printf '%%s\n' '%s' >&2; done
exit 6`, stdoutFragment, cause, chatter)
	err := (Git{}).Check(t.Context(), candidate, command)
	var failure *checkFailure
	if !errors.Is(err, ErrCheckFailed) || !errors.As(err, &failure) {
		t.Fatalf("expected a classified integration check failure: %v", err)
	}
	if failure.summary != cause {
		t.Fatalf("summary = %q, want the separately framed stderr cause %q", failure.summary, cause)
	}
	if strings.Contains(err.Error(), stdoutFragment) || strings.Contains(failure.summary, "error:") {
		t.Fatalf("a partial stdout record leaked into the cause: %q", err.Error())
	}
}

func TestCheckPemBodyNeverPromotedByEarlyFallback(t *testing.T) {
	// Synthetic opaque body lines that appear nowhere in the environment:
	// without BEGIN/END framing the redactor cannot recognize them, so a
	// recovered record must never be a key body line.
	const (
		bodyOne = "Zk9wYXF1ZS1rZXktYm9keS1saW5lLW9uZS1vcGFxdWU"
		bodyTwo = "MmJvZHktbGluZS1vcGFxdWUta2V5LXRleHQtbm90LWVudg"
		chatter = "verbose teardown filler padding lines"
	)
	for _, tc := range []struct {
		name, marker string
	}{
		{"plain begin marker", `-----BEGIN PRIVATE KEY-----`},
		{"terminal-obscured begin marker", `-----\033[31mBEGIN PRIVATE KEY\033[0m-----`},
		{"stray end marker", `-----END PRIVATE KEY-----`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := &Candidate{
				Dir: t.TempDir(), Head: strings.Repeat("a", 40), branch: "refs/heads/dev", remote: "/unused",
			}
			command := fmt.Sprintf(`printf '%%s\n' '%s' '%s' '%s' '%s'
for i in $(seq 600); do printf '%%s\n' '%s' >&2; done
exit 7`, tc.marker, bodyOne, bodyTwo, `-----END PRIVATE KEY-----`, chatter)
			err := (Git{}).Check(t.Context(), candidate, command)
			var failure *checkFailure
			if !errors.Is(err, ErrCheckFailed) || !errors.As(err, &failure) {
				t.Fatalf("expected a classified integration check failure: %v", err)
			}
			for _, view := range []string{err.Error(), failure.summary, failure.tail} {
				if strings.Contains(view, bodyOne) || strings.Contains(view, bodyTwo) {
					t.Errorf("diagnostic promoted an unframable key body fragment: %q", view)
				}
			}
			if strings.Contains(failure.summary, "PRIVATE KEY") {
				t.Errorf("summary promoted a key marker: %q", failure.summary)
			}
			if want := chatter + " (command exited with status 7)"; failure.summary != want {
				t.Fatalf("summary = %q, want the disarmed chatter with exit context %q", failure.summary, want)
			}
		})
	}
}

func TestCheckUnrankedChatterKeepsExitContext(t *testing.T) {
	candidate := &Candidate{
		Dir: t.TempDir(), Head: strings.Repeat("a", 40), branch: "refs/heads/dev", remote: "/unused",
	}
	command := "printf '%s\\n' 'teardown chatter only' 'teardown chatter only'; exit 4"
	err := (Git{}).Check(t.Context(), candidate, command)
	var failure *checkFailure
	if !errors.Is(err, ErrCheckFailed) || !errors.As(err, &failure) {
		t.Fatalf("expected a classified integration check failure: %v", err)
	}
	if want := "teardown chatter only (command exited with status 4)"; failure.summary != want {
		t.Fatalf("summary = %q, want the unranked line with exit context %q", failure.summary, want)
	}
}

func TestCheckLateRankedCauseBeatsEarlyRecord(t *testing.T) {
	const (
		early   = "stage gate: sample dataset absent"
		chatter = "verbose teardown filler padding lines"
		ranked  = "error: late ranked blocker"
	)
	candidate := &Candidate{
		Dir: t.TempDir(), Head: strings.Repeat("a", 40), branch: "refs/heads/dev", remote: "/unused",
	}
	command := fmt.Sprintf(`printf '%%s\n' '%s' >&2
for i in $(seq 600); do printf '%%s\n' '%s' >&2; done
printf '%%s\n' '%s'
exit 5`, early, chatter, ranked)
	err := (Git{}).Check(t.Context(), candidate, command)
	var failure *checkFailure
	if !errors.Is(err, ErrCheckFailed) || !errors.As(err, &failure) {
		t.Fatalf("expected a classified integration check failure: %v", err)
	}
	if failure.summary != ranked {
		t.Fatalf("summary = %q, want the late ranked cause %q", failure.summary, ranked)
	}
	if strings.Contains(failure.summary, early) {
		t.Fatal("recovery overrode a ranked tail selection")
	}
}

func TestCheckRankedCauseSurvivesOtherStreamOverflow(t *testing.T) {
	const (
		early   = "stage gate: sample dataset absent"
		chatter = "verbose teardown filler padding lines\n"
		ranked  = "error: late blocker at https://[REDACTED]@fixture.test"
	)
	var out checkOutput
	capture := &checkCapture{out: &out}
	stdout := checkOutputStream{capture: capture}
	stderr := checkOutputStream{capture: capture, early: &checkEarlyRecord{}}

	// Simulate a stderr backlog draining after stdout. The explicit error
	// also spans two separate reads, with a stderr record between them.
	_, _ = io.WriteString(&stderr, early+"\n")
	_, _ = io.WriteString(&stdout, "error: late blocker at https://fixture-user:")
	_, _ = io.WriteString(&stderr, chatter)
	_, _ = io.WriteString(&stdout, "fixture-password@fixture.test\n")
	_, _ = io.WriteString(&stdout, "error: st")
	_, _ = io.WriteString(&stderr, strings.Repeat(chatter, checkOutputLimit/len(chatter)+2))

	redactor := newCheckRedactor(nil, "")
	safe := redactor.redact(out.completeLines())
	if !out.full || stderr.early.kept != early || strings.Contains(safe, "late blocker") {
		t.Fatal("fixture must retain the early record and evict the ranked error from the shared tail")
	}
	streamTails := redactor.redact(stdout.tail.terminatedLines()) + "\n" +
		redactor.redact(stderr.tail.terminatedLines())
	if got := selectCheckSummary(safe, out.full, stderr.early.kept, "exit", streamTails); got != ranked {
		t.Fatalf("summary = %q, want the redacted ranked cause %q", got, ranked)
	}
}

func TestCheckSummaryBoundsMultibyteLine(t *testing.T) {
	summary := checkFailureSummary("error: " + strings.Repeat("界", 200) + " missing dependency\nFAIL\nteardown")
	if len(summary) > checkSummaryLimit || !utf8.ValidString(summary) ||
		!strings.HasPrefix(summary, "error: ") || !strings.HasSuffix(summary, "missing dependency") {
		t.Fatalf("unexpected long-line summary %q", summary)
	}
}

func TestCheckSummarySelectsUsefulFailure(t *testing.T) {
	const (
		aggregate      = "FAIL example.test/pkg 0.010s"
		rollup         = "FAIL example.test/pkg [build failed]"
		caseMarker     = "--- FAIL: TestExample (0.00s)"
		assertion      = "got 0, want 1"
		strong         = "error: missing dependency"
		bareSource     = "broken.go:3:9: undefined: missingSymbol"
		relativeSource = "pkg/util/sort.go:41:7: assignment mismatch: 2 variables but 1 value"
		absoluteSource = "/home/ci/src/net/dial.go:88:12: cannot use nil as int value"
		windowsSource  = `C:\src\pkg\broken.cs:3:9: cannot convert string to int`
		lineOnlySource = "lint.py:7: unexpected indent"
		setupRollup    = "FAIL example.test/pkg [setup failed]"
		teardownRollup = "FAIL example.test/pkg [teardown failed]"
		lintRollup     = "FAIL example.test/pkg [lint failed]"
		hyphenRollup   = "FAIL example.test/pkg [pre-build failed]"
		failedRollup   = "FAIL example.test/pkg [failed]"
		causedRollup   = "FAIL example.test/pkg [setup failed: exit 12]"
		explicitCause  = `error: cannot find package "mod/pkg"`
	)
	for _, tc := range []struct {
		name  string
		lines []string
		want  string
	}{
		{"case before aggregate", []string{caseMarker, aggregate}, caseMarker},
		{"plain assertion before chatter", []string{assertion, aggregate, "teardown complete"}, assertion},
		{"plain assertion before status", []string{assertion, "tests failed"}, assertion},
		{"latest detail", []string{caseMarker, assertion, aggregate}, assertion},
		{"latest case", []string{assertion, caseMarker, aggregate}, caseMarker},
		{"strong error first", []string{strong, caseMarker, assertion, aggregate}, strong},
		{"latest strong error", []string{"fatal: earlier error", strong, aggregate}, strong},
		{"explicit error before source diagnostic", []string{"fatal: corrupt cache", absoluteSource, aggregate}, "fatal: corrupt cache"},
		{"aggregate fallback", []string{"ok dependency", "FAIL other.test/pkg 0.020s", aggregate, "teardown complete"}, aggregate},
		{"plain fallback", []string{"starting check", "dependency is missing"}, "dependency is missing"},
		{"bare source diagnostic", []string{bareSource, aggregate}, bareSource},
		{"relative source diagnostic", []string{relativeSource, aggregate}, relativeSource},
		{"absolute source diagnostic", []string{absoluteSource, aggregate}, absoluteSource},
		{"windows source diagnostic", []string{windowsSource, aggregate}, windowsSource},
		{"source diagnostic without column", []string{lineOnlySource, aggregate}, lineOnlySource},
		{"latest source diagnostic", []string{bareSource, relativeSource, aggregate}, relativeSource},
		{"source diagnostic after case and assertion", []string{caseMarker, assertion, bareSource, aggregate}, bareSource},
		{"case after source diagnostic", []string{bareSource, caseMarker, aggregate}, caseMarker},
		{"source diagnostic before rollup", []string{relativeSource, rollup, "teardown complete"}, relativeSource},
		{"build rollup fallback", []string{"starting build", rollup, "teardown complete"}, rollup},
		{"newest build rollup", []string{"FAIL other.test/pkg 0.020s", aggregate, rollup}, rollup},
		{"setup rollup loses to case", []string{caseMarker, setupRollup}, caseMarker},
		{"setup rollup loses to source diagnostic", []string{relativeSource, setupRollup}, relativeSource},
		{"teardown rollup loses to assertion", []string{assertion, teardownRollup}, assertion},
		{"lint rollup loses to source diagnostic", []string{bareSource, lintRollup}, bareSource},
		{"hyphenated phase rollup loses to case", []string{caseMarker, hyphenRollup}, caseMarker},
		{"uppercase phase rollup loses to case", []string{caseMarker, "FAIL example.test/pkg [SETUP FAILED]"}, caseMarker},
		{"latest phase rollup among aggregates", []string{aggregate, setupRollup}, setupRollup},
		{"explicit cause before setup rollup", []string{explicitCause, setupRollup}, explicitCause},
		{"explicit cause before detailed bracketed cause", []string{"fatal: cache corrupted", causedRollup}, "fatal: cache corrupted"},
		{"detailed bracketed cause beats later aggregate", []string{causedRollup, aggregate}, causedRollup},
		{"explicit bracketed cause beats later case", []string{"FAIL suite [permission denied]", caseMarker, setupRollup}, "FAIL suite [permission denied]"},
		{"failure with trailing cause beats later aggregate", []string{"FAIL suite 0.010s: dependency unavailable", setupRollup}, "FAIL suite 0.010s: dependency unavailable"},
		{"setup rollup fallback", []string{"starting check", setupRollup, "teardown complete"}, setupRollup},
		{"bare failed rollup fallback", []string{"starting check", failedRollup, "teardown complete"}, failedRollup},
		{"source cause survives later chatter", []string{absoluteSource,
			"https://ci.example.test/runs/main.go:3:9: cached", "12:34:56: complete",
			"0.010s:42: elapsed", "hint: see main.go:3:9: cached", "main.go:3:9:", "error:"}, absoluteSource},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := checkFailureSummary(strings.Join(tc.lines, "\n")); got != tc.want {
				t.Fatalf("summary = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCheckFailureRedactsURIUserinfo(t *testing.T) {
	const prefix = "error: could not connect to "
	for _, tc := range []struct {
		name, input, want string
	}{
		{"postgres", "postgres://fixture-user:fixture-password@db.example.test:5432/app", "postgres://[REDACTED]@db.example.test:5432/app"},
		{"extended scheme and IPv6", "AMQP+tls.v1-test://fixture-user:fixture%40password@[2001:db8::1]:5671/vhost", "AMQP+tls.v1-test://[REDACTED]@[2001:db8::1]:5671/vhost"},
		{"username only and ANSI", "redis\x1b[31ms\x1b[0m://fixture-user@cache.example.test/0", "rediss://[REDACTED]@cache.example.test/0"},
		{"last authority at sign", "amqp://fixture-user:fixture@password@broker.example.test/vhost", "amqp://[REDACTED]@broker.example.test/vhost"},
		{"multiple URIs and prose", "ldap://fixture-user@directory.example.test and ftp://fixture-user@files.example.test, notify ops@example.test", "ldap://[REDACTED]@directory.example.test and ftp://[REDACTED]@files.example.test, notify ops@example.test"},
		{"path at sign", "amqp://broker.example.test/vhost@blue", "amqp://broker.example.test/vhost@blue"},
		{"query at sign", "amqp://broker.example.test?topic=jobs@blue", "amqp://broker.example.test?topic=jobs@blue"},
		{"fragment at sign", "amqp://broker.example.test#jobs@blue", "amqp://broker.example.test#jobs@blue"},
		{"empty authority", "file:///tmp/jobs@blue", "file:///tmp/jobs@blue"},
		{"whitespace after authority", "amqp://broker.example.test\u00a0ops@example.test", "amqp://broker.example.test ops@example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := &Candidate{
				Dir: t.TempDir(), Head: strings.Repeat("a", 40), branch: "refs/heads/dev", remote: "/unused",
			}
			const trailer = "\nFAIL\nteardown complete\n"
			command := "printf '%s\\n' '" + prefix + tc.input + "' 'FAIL' 'teardown complete'; exit 3"
			err := (Git{}).Check(t.Context(), candidate, command)
			var failure *checkFailure
			if !errors.Is(err, ErrCheckFailed) || !errors.As(err, &failure) {
				t.Fatal("expected a classified integration check failure")
			}
			for _, diagnostic := range []struct{ name, got, want string }{
				{"error", err.Error(), ErrCheckFailed.Error() + ": " + prefix + tc.want},
				{"summary", failure.summary, prefix + tc.want},
				{"tail", failure.tail, prefix + tc.want + trailer},
			} {
				if strings.Contains(diagnostic.got, "fixture") {
					t.Errorf("%s retained synthetic userinfo", diagnostic.name)
				}
				if diagnostic.got != diagnostic.want {
					t.Errorf("%s did not preserve the expected redacted connection cause", diagnostic.name)
				}
			}
		})
	}
}
