package team

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// nativeCaptureKind is the capture outcome for the native source itself,
// decided by spoolNativeCapture from what it observed, never parsed from a
// diagnostic.
type nativeCaptureKind int

const (
	// nativeOutcomeDisabledByFlag: the launch disabled persistence; final.
	nativeOutcomeDisabledByFlag nativeCaptureKind = iota + 1
	// nativeOutcomeUnsupportedCLI: no adapter for this CLI; final.
	nativeOutcomeUnsupportedCLI
	// nativeOutcomeExpectedMissing: the source was discovered cleanly and
	// holds no allowlisted native session files; final — an empty source
	// is not pinned forever.
	nativeOutcomeExpectedMissing
	// nativeOutcomeReadFailure: a discovery or copy read/copy failure left
	// original bytes uncaptured (possibly after spooling others); retryable.
	nativeOutcomeReadFailure
)

// nativeCaptureOutcome is the source-level capture outcome returned
// alongside the evidence. It is only ever returned once the capture has
// written its evidence — a hard spool error is returned as the bare
// underlying error, never wrapped in this type.
type nativeCaptureOutcome struct {
	kind nativeCaptureKind
	err  error
}

func (e *nativeCaptureOutcome) Error() string { return e.err.Error() }
func (e *nativeCaptureOutcome) Unwrap() error { return e.err }

// retryable reports whether the recorded source may still yield
// uncaptured original bytes on a later attempt.
func (e *nativeCaptureOutcome) retryable() bool { return e.kind == nativeOutcomeReadFailure }

// spoolNativeCapture discovers the allowlisted native files for one
// launch, copies their exact bytes into spoolDir/native/<name>, builds the
// normalized evidence (including raw-stream fallback and explicit gaps) and
// writes spoolDir/evidence.json. It returns the evidence and the capture
// outcome as the returned error, so the launch journal records the gap in
// its summary too.
//
// Every per-file read or copy error is recorded as a gap and does not stop
// the remaining files from being preserved. A failure to create the spool
// or write the evidence file is a hard spool error and is returned as is.
//
// The outcome is a value the caller reads, never diagnostic wording: a
// nativeCaptureOutcome classifies the source itself. An expected absence —
// a clean discovery that found no allowlisted files, a disabled flag, an
// unsupported CLI — ends the record and never pins an empty source; a
// source that may still hold uncaptured bytes — any discovery or copy read
// failure, whether or not other files were spooled — is kept for a later
// attempt. A hard spool error is returned bare so a caller never decides
// the source is spent on a spool failure.
func spoolNativeCapture(spoolDir string, plan nativeCapturePlan, rawStdout []byte) (nativeEvidence, error) {
	if spoolDir == "" {
		return nativeEvidence{}, errors.New("native capture spool directory unavailable")
	}
	if err := os.MkdirAll(spoolDir, 0o700); err != nil {
		return nativeEvidence{}, err
	}
	discovery := discoverNativeFilesOutcome(plan.CLI, plan.StateDir, plan.Roots)
	gaps := discovery.gaps
	spooled := make([]nativeFile, 0, len(discovery.files))
	copyFailed := 0
	for _, file := range discovery.files {
		if err := copyNativeToSpool(spoolDir, file); err != nil {
			gaps = append(gaps, nativeGap{Reason: nativeGapReadError, File: file.Name, Detail: scrubNativeErr(err, file.path)})
			copyFailed++
			continue
		}
		spooled = append(spooled, file)
	}
	ev := buildNativeEvidence(plan, spooled, rawStdout, gaps)
	// Per-request usage facts: derived only from the evidence above,
	// written next to it and summarized inside it. A failure is a spool
	// failure like an evidence write failure, never silently dropped.
	counts, facts, err := writeUsageFacts(spoolDir, ev, plan.Launch)
	if err != nil {
		return ev, err
	}
	ev.UsageCounts = &counts
	if err := writeNativeEvidence(spoolDir, ev); err != nil {
		return ev, err
	}
	// The credential-selection record (#1194): one actual launch's
	// selection sidecar beside usage.json, derived only from the configured
	// facts the round loop carried here and the request evidence above. A
	// recovery rescan (plan.Sel nil) never fabricates one.
	if plan.Sel != nil {
		if err := writeSelectionFacts(spoolDir, *plan.Sel, plan.Attempt, launchSwitch{
			PreviousProvider: plan.PreviousProvider,
			PreviousModel:    plan.PreviousModel,
			SwitchReason:     plan.SwitchReason,
		}, counts, facts); err != nil {
			return ev, err
		}
	}
	// The capture outcome is decided from what discovery and copy
	// observed, shared through nativeDiscovery.ioFailures — never from a
	// diagnostic string.
	readFailures := copyFailed + discovery.ioFailures
	switch {
	case len(plan.DisabledFlags) > 0:
		return ev, &nativeCaptureOutcome{kind: nativeOutcomeDisabledByFlag, err: fmt.Errorf("%s: %s (raw stream capture continues; remove %s to persist native sessions)",
			nativeGapDisabledByFlag, strings.Join(plan.DisabledFlags, " "), strings.Join(plan.DisabledFlags, " "))}
	case plan.CLI == "":
		return ev, &nativeCaptureOutcome{kind: nativeOutcomeUnsupportedCLI, err: fmt.Errorf("%s: unsupported CLI", nativeGapUnsupportedCLI)}
	case readFailures > 0:
		// Some or all discovered files could not be read or copied: the
		// source may still hold uncaptured original bytes.
		return ev, &nativeCaptureOutcome{kind: nativeOutcomeReadFailure, err: fmt.Errorf("%d of %d discovered native session file(s) were not spooled; %d discovery read failure(s) were recorded", copyFailed, len(discovery.files), discovery.ioFailures)}
	case len(spooled) == 0:
		return ev, &nativeCaptureOutcome{kind: nativeOutcomeExpectedMissing, err: fmt.Errorf("%s: the CLI produced no allowlisted native session files", nativeGapExpectedMissing)}
	}
	return ev, nil
}

func copyNativeToSpool(spoolDir string, file nativeFile) error {
	target := filepath.Join(spoolDir, filepath.FromSlash(nativeSpoolPrefix), filepath.FromSlash(file.Name))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".native-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	n, digest, err := streamNativeFile(file, tmp)
	if err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = n
	_ = digest
	if err := os.Rename(tmpName, target); err != nil {
		return err
	}
	return nil
}

func writeNativeEvidence(spoolDir string, ev nativeEvidence) error {
	b, err := json.MarshalIndent(ev, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	target := filepath.Join(spoolDir, nativeEvidenceName)
	tmp, err := os.CreateTemp(spoolDir, ".evidence-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, target)
}
