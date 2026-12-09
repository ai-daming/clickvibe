package mergequeue

import (
	"errors"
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
