package team

// The trusted formal-container backend seam (issue #1221). The separate
// taskservices package owns the actual container work: Prepare starts the
// task's isolated container group — every declared project service on a
// private network, then the check container staged with the candidate
// snapshot — and hands back a Run whose Command is the trusted
// `docker start --attach` client. The team owns that client process's
// wait, the engine-confirmed result and the bounded cleanup order; it
// never talks to a container runtime itself.

import (
	"context"
	"io"
	"os/exec"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/taskservices"
)

// serviceRun is the team-side contract of one prepared formal container
// run (issue #1221). Command is the trusted `docker start --attach` client
// the team starts and waits on; Close is the backend's bounded cleanup and
// runs only after the command wait — and on every error path; Result
// reads the container's actual state from the engine, so the evidence
// names engine truth instead of the docker client's exit. The backend's
// *taskservices.Run satisfies this exactly; the narrow interface keeps the
// team's evidence contract independent of the backend type's internals and
// lets tests inject fakes.
type serviceRun interface {
	Command() *exec.Cmd
	Close() error
	Result(ctx context.Context) (started bool, exitCode int, err error)
}

// servicePrepare is the trusted formal-container backend seam (issue
// #1221): production delegates to the separate taskservices backend, whose
// Prepare receives the trusted service state directory, the project's
// declared service set, the marker-free check argv and the exported
// candidate tree as a tar stream. It is a variable only so tests can
// replace it; the team never executes a container itself.
var servicePrepare = func(ctx context.Context, stateDir string, services map[string]protocol.Service, argv []string, source io.Reader) (serviceRun, error) {
	run, err := taskservices.Prepare(ctx, stateDir, services, argv, source)
	if err != nil {
		return nil, err
	}
	return taskservicesRun{run: run}, nil
}

// taskservicesRun adapts the backend's Run to the team's serviceRun
// contract without re-deriving any of its facts.
type taskservicesRun struct{ run *taskservices.Run }

func (a taskservicesRun) Command() *exec.Cmd { return a.run.Command }

func (a taskservicesRun) Close() error { return a.run.Close() }

func (a taskservicesRun) Result(ctx context.Context) (bool, int, error) { return a.run.Result(ctx) }
