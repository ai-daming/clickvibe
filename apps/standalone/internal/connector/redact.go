package connector

import (
	"github.com/ai-daming/clickvibe/apps/standalone/internal/dialog"
)

var (
	causef     = dialog.Causef
	failf      = dialog.Failf
	failStatus = dialog.FailStatus
	errMessage = dialog.ErrMessage
	redact     = dialog.Redact
)

const maxCauseRunes = dialog.MaxCauseRunes

type phaseErr = dialog.PhaseError
