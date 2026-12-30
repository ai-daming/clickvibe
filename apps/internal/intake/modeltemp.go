package intake

import (
	"fmt"
	"os"
	"time"

	tw "github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

// Recovery of abandoned model work directories. A model call runs in a
// marked cv-model-* temp directory whose marker lock the model subprocess
// inherits through startModel's platform handle handoff, so a parent crash cannot
// make a live run look abandoned. The shared tempwrite scan after each
// model call removes only strictly stale, same-user, marked, unlocked
// directories; legacy cv-model-* names without a matching marker, locked
// directories and symlinked names are never touched, and a failed
// reclamation keeps the directory for a later retry with a bounded
// redacted note.

const modelTempPrefix = "cv-model-"

// modelTempRoot returns the parent directory of the per-call model work
// directory; the fixture hook is nil in production, so the system temp root
// is used.
func modelTempRoot() string {
	if modelTempRootFixture != nil {
		return modelTempRootFixture()
	}
	return os.TempDir()
}

func modelTempNote(note string) {
	os.Stderr.WriteString("intake temp: " + note + "\n")
}

func reclaimModelTemp(root string, now time.Time, warn func(string)) int {
	n := reclaimModelTempWith(root, now, warn, func(r *os.Root, name string) error { return r.RemoveAll(name) })
	if n > 0 {
		os.Stderr.WriteString(fmt.Sprintf("intake temp: reclaimed %d\n", n))
	}
	return n
}

func reclaimModelTempWith(root string, now time.Time, warn func(string), remove func(*os.Root, string) error) int {
	// Unlike the payload mechanism's residue, the directory interior is
	// the model CLI's workspace and may hold arbitrary files; the matching
	// marker and the inherited lock are the ownership evidence here. The
	// removal stays anchored in the directory root, so a name swapped for
	// a link or another directory mid-round is never followed.
	labelled := func(note string) {
		if warn != nil {
			warn("model " + note)
		}
	}
	return tw.ReclaimWith(root, modelTempPrefix, nil, remove, now, labelled)
}
