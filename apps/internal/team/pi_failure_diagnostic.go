package team

import "regexp"

var piSessionCreationWarning = regexp.MustCompile(`(?m)^Warning: No project session found with id '[^'\r\n]+'; creating a new session with that id\.(?:\r?\n|$)`)

// piFailureText removes the new-session notice before stderr is flattened
// and bounded. The exit status remains even if the notice was all of stderr.
func piFailureText(exitStatus, stderr string) string {
	if detail := piSessionCreationWarning.ReplaceAllString(stderr, ""); detail != "" {
		return exitStatus + "\n" + detail
	}
	return exitStatus
}
