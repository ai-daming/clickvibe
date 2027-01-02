package team

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func serviceCheckEntry(argv []string) ([]string, bool) {
	if len(argv) == 0 || argv[0] != protocol.ServiceCheckMarker {
		return nil, false
	}
	return argv[1:], true
}

type serviceCheckOutcome struct {
	outcome  string
	started  *bool
	exitCode *int
	err      error
}

func (t *team) executeServiceCheck(build isolatedCommand, ctx context.Context, argv []string, wt, commit string,
	meta checkEvidenceRun, stdout, stderr io.Writer, gaps *checkGapRecorder) serviceCheckOutcome {
	unexecuted := func(err error) serviceCheckOutcome {
		gaps.add("no exit status: the container check did not start")
		started := false
		outcome, cause, _ := checkInterruption(ctx)
		if outcome == "" {
			outcome = CheckStartFailed
		} else {
			err = fmt.Errorf("%s: %w", cause, err)
		}
		return serviceCheckOutcome{outcome: outcome, started: &started, err: err}
	}
	stateDir := serviceStatePath(ctx)
	switch {
	case stateDir == "":
		return unexecuted(errors.New("task services runtime: Runner service state is unavailable"))
	case !fullGitSHA(commit):
		return unexecuted(errors.New("task services source: candidate commit could not be confirmed"))
	case len(argv) < 2:
		return unexecuted(errors.New("task services setup: check requires an image and a program"))
	case meta.Tests != nil:
		return unexecuted(errors.New("task services setup: check_evidence is unsupported for a container check"))
	}
	source, err := exportServiceSource(build, ctx, wt, commit, stateDir)
	if err != nil {
		return unexecuted(err)
	}
	defer source.Close()
	prepared, err := servicePrepare(ctx, stateDir, meta.Services, argv, source)
	if err != nil {
		return unexecuted(err)
	}

	cmd := prepared.Command()
	if cmd == nil {
		return unexecuted(errors.Join(errors.New("task services check start: launcher unavailable"), prepared.Close()))
	}
	bounded := &boundedTail{max: textBound}
	watch, err := attachSandboxDrain(cmd, stdout, io.MultiWriter(bounded, stderr), nil)
	if err != nil {
		return unexecuted(errors.Join(errors.New("task services check start: could not launch attach client"), prepared.Close()))
	}
	t.recordSession(watch.cmd.Process.Pid)
	waitErr, drain := watch.wait()

	started, code, engineErr := prepared.Result(ctx)
	closeErr := prepared.Close()
	if closeErr != nil {
		gaps.add(t.checkDiagnostic(closeErr.Error()))
	}
	if engineErr != nil {
		gaps.add(t.checkDiagnostic(engineErr.Error()))
	}
	var result serviceCheckOutcome
	if started || engineErr == nil {
		result.started = &started
	}
	if started && engineErr == nil {
		result.exitCode = &code
	}
	if outcome, cause, gap := checkInterruption(ctx); outcome != "" {
		if gap != "" {
			gaps.add(gap)
		}
		result.outcome = outcome
		result.err = errors.Join(errors.New("task services check execution: "+cause), closeErr)
		return result
	}
	if !started && engineErr == nil {
		return unexecuted(errors.Join(errors.New("task services check start: container never started"), closeErr))
	}
	result.outcome = CheckFailed
	switch {
	case engineErr != nil:
		result.err = engineErr
	case drain.interrupted:
		result.err = fmt.Errorf("task services check execution: %s", drain.err)
	case code != 0:
		result.err = fmt.Errorf("task services check execution: exit %d", code)
		if tail := bounded.bytes(); len(tail) != 0 {
			result.err = fmt.Errorf("%w: %s", result.err, t.checkDiagnostic(tailLine(string(tail))))
		}
	case waitErr != nil:
		result.err = errors.New("task services check execution: container output attachment failed")
	case closeErr == nil:
		result.outcome = CheckPassed
	}
	result.err = errors.Join(result.err, closeErr)
	return result
}

// The archive is opened only by the Runner. Unlink it before running Git
// so that a killed check owner leaves no candidate archive to recover.
func exportServiceSource(build isolatedCommand, ctx context.Context, wt, commit, stateDir string) (*os.File, error) {
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, errors.New("task services source: cannot prepare private archive directory")
	}
	f, err := os.CreateTemp(stateDir, "service-source-*.tar")
	if err != nil {
		return nil, errors.New("task services source: cannot open private archive")
	}
	fail := func(reason string) (*os.File, error) {
		_ = f.Close()
		return nil, errors.New("task services source: " + reason)
	}
	if err := os.Remove(f.Name()); err != nil {
		return fail("cannot unlink private archive")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd, waitStarted, err := build.gitCommand(ctx, []string{"archive", "--format=tar", commit}, wt)
	if err != nil {
		return fail("Git archive sandbox unavailable")
	}
	cmd.Stdout = f
	if err := cmd.Start(); err != nil {
		return fail("Git archive could not start")
	}
	if waitStarted != nil {
		if err := waitStarted(); err != nil {
			cancel()
			_ = cmd.Wait()
			return fail("Git archive sandbox refused execution")
		}
	}
	if err := cmd.Wait(); err != nil {
		return fail("Git could not export the candidate commit")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fail("cannot rewind private archive")
	}
	return f, nil
}
