package execprep

import (
	protocol "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"testing"
)

// The execprep Stage constants must stay aliases of the authoritative wire
// vocabulary in protocol (#1025): a rename here would silently fork it.
func TestStageConstantsAreWireVocabulary(t *testing.T) {
	pairs := map[string]string{
		StageSpec:         protocol.EnvStageSpec,
		StageHostEntry:    protocol.EnvStageHostEntry,
		StageCache:        protocol.EnvStageCache,
		StageReleasePath:  protocol.EnvStageReleasePath,
		StageWriteGuard:   protocol.EnvStageWriteGuard,
		StageProvision:    protocol.EnvStageProvision,
		StageValidate:     protocol.EnvStageValidate,
		StageReleaseEntry: protocol.EnvStageReleaseEntry,
		StageNPM:          protocol.EnvStageNPM,
	}
	for stage, wire := range pairs {
		if stage != wire || !protocol.ValidEnvStage(stage) {
			t.Errorf("stage %q diverged from wire vocabulary %q", stage, wire)
		}
	}
}
