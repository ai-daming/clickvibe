package team

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// spoolNativeCapture discovers the allowlisted native files for one
// launch, copies their exact bytes into spoolDir/native/<name>, builds the
// normalized evidence (including raw-stream fallback and explicit gaps) and
// writes spoolDir/evidence.json. It returns the evidence and a bounded gap
// error when native originals are unavailable (disabled flag or expected
// missing), so the launch journal records the gap in its summary too.
//
// Per-file read errors are recorded as gaps and do not stop the remaining
// files from being preserved. A failure to create the spool or write the
// evidence file is returned as a hard spool error.
func spoolNativeCapture(spoolDir string, plan nativeCapturePlan, rawStdout []byte) (nativeEvidence, error) {
	if spoolDir == "" {
		return nativeEvidence{}, errors.New("native capture spool directory unavailable")
	}
	if err := os.MkdirAll(spoolDir, 0o700); err != nil {
		return nativeEvidence{}, err
	}
	files, gaps := discoverNativeFiles(plan.CLI, plan.StateDir, plan.Roots)
	spooled := make([]nativeFile, 0, len(files))
	for _, file := range files {
		if err := copyNativeToSpool(spoolDir, file); err != nil {
			gaps = append(gaps, nativeGap{Reason: nativeGapReadError, File: file.Name, Detail: scrubNativeErr(err, file.path)})
			continue
		}
		spooled = append(spooled, file)
	}
	ev := buildNativeEvidence(plan, spooled, rawStdout, gaps)
	// Per-request usage facts: derived only from the evidence above,
	// written next to it and summarized inside it. A failure is a spool
	// failure like an evidence write failure, never silently dropped.
	counts, err := writeUsageFacts(spoolDir, ev, plan.Launch)
	if err != nil {
		return ev, err
	}
	ev.UsageCounts = &counts
	if err := writeNativeEvidence(spoolDir, ev); err != nil {
		return ev, err
	}
	if len(spooled) == 0 {
		if len(plan.DisabledFlags) > 0 {
			return ev, fmt.Errorf("%s: %s (raw stream capture continues; remove %s to persist native sessions)",
				nativeGapDisabledByFlag, strings.Join(plan.DisabledFlags, " "), strings.Join(plan.DisabledFlags, " "))
		}
		if plan.CLI == "" {
			return ev, fmt.Errorf("%s: unsupported CLI", nativeGapUnsupportedCLI)
		}
		return ev, fmt.Errorf("%s: the CLI produced no allowlisted native session files", nativeGapExpectedMissing)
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
