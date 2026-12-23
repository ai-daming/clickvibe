package protocol

import (
	"encoding/hex"
	"time"
)

const (
	ExecGitPath    = "git/"
	ExecBundlePath = ExecGitPath + "bundle"

	MaxGitBundleBytes  = 256 << 20
	MaxGitResultBytes  = 16 << 20
	GitTransferTimeout = 2 * time.Minute
)

func GitOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
