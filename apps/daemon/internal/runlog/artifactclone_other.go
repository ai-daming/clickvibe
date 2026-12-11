//go:build !darwin

package runlog

import "os"

// cloneArtifact is the no fast-path branch of one retention on platforms
// without a whole-file clone facility: Linux retains through extent
// discovery in copyArtifactContent, and the remaining platforms through the
// dense pass. The caller always falls back to the streaming copy.
func cloneArtifact(scope *os.Root, root, tmpRel string, src *os.File, size int64) error {
	return errArtifactCloneUnavailable
}
