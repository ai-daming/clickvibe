package main

import (
	"net/http"

	"github.com/ai-daming/clickvibe/apps/internal/consolepath"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
)

// rootMux builds the production root HTTP wiring: the console Server.Handler
// under /, the optional Intake registry under its /api/v1/intake/ prefix, all
// wrapped with consolepath.GuardPaths so the outermost ServeMux — like the
// inner muxes — answers illegal console paths with a first-response 404
// carrying no Location instead of cleaning and 307-redirecting them (#1134).
func rootMux(console http.Handler, intake http.Handler) http.Handler {
	// main passes channels.Registry as an http.Handler interface, so a nil
	// *intakeapi.Registry (Intake not configured) arrives as a non-nil
	// interface. Recover the nil semantics before the registration check.
	if reg, ok := intake.(*intakeapi.Registry); ok && reg == nil {
		intake = nil
	}
	mux := http.NewServeMux()
	mux.Handle("/", console)
	if intake != nil {
		mux.Handle(intakeapi.Prefix, intake)
	}
	return consolepath.GuardPaths(mux)
}
