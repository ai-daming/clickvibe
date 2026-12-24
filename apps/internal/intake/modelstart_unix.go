//go:build !windows

package intake

import (
	"os"
	"os/exec"
)

// startModel launches the model CLI on Unix with the marker lock inherited
// as descriptor 3 and, when a call is captured, its spool occupancy lock as
// descriptor 4: as long as the CLI lives, the directory it works in stays
// locked and the call spool stays occupied even if this process dies.
func startModel(cmd *exec.Cmd, locks ...*os.File) error {
	cmd.ExtraFiles = locks
	return cmd.Start()
}
