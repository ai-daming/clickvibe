//go:build !linux

package node

import "context"

// enterTeamScopeFn is the seam tests replace so Serve/Execute stay
// deterministic: production always uses the real enterTeamScope (a no-op
// off Linux).
var enterTeamScopeFn = func(Config, context.Context) error { return nil }

func (Config) enterTeamScope(context.Context) error  { return nil }
func (Config) prepareTeamPool(context.Context) error { return nil }
