//go:build !linux

package node

import "context"

func (Config) enterTeamScope(context.Context) error  { return nil }
func (Config) prepareTeamPool(context.Context) error { return nil }
