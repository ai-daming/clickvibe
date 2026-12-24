//go:build !windows

package intake

import (
	"os"
	"os/exec"
)

// startModel launches the model CLI on Unix with the marker lock inherited
// as descriptor 3: as long as the CLI lives, the directory it works in
// stays locked even if this process dies.
func startModel(cmd *exec.Cmd, lock *os.File) error {
	cmd.ExtraFiles = []*os.File{lock}
	return cmd.Start()
}
