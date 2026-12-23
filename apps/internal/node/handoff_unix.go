//go:build !windows

package node

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// startTeamProcess hands the slot lock to the team child as descriptor 3
// and detaches it into its own session, exactly as start always did.
func startTeamProcess(cmd *exec.Cmd, lock *os.File) error {
	cmd.ExtraFiles = []*os.File{lock}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd.Start()
}

// inheritedTeamLock receives the owner descriptor passed as fd 3 by
// startTeamProcess and drops it from the exec-on set so descendant
// processes never inherit it again.
func inheritedTeamLock() (*os.File, error) {
	lock := os.NewFile(3, "team")
	if lock == nil {
		return nil, errors.New("missing owner descriptor")
	}
	syscall.CloseOnExec(3)
	return lock, nil
}
