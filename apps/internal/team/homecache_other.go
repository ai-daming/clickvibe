//go:build !linux

package team

import "context"

func (t *team) prepareCheckHome(ctx context.Context, home string) (context.Context, func(), func(), error) {
	snapshot, err := t.projectHome(home)
	if err != nil {
		t.homeCacheNote(ctx, err)
	}
	if snapshot == nil {
		return ctx, nil, func() {}, nil
	}
	return ctx, func() {
		if err := snapshot.Promote(); err != nil {
			t.homeCacheNote(ctx, err)
		}
	}, snapshot.Close, nil
}

func (s *toolSession) prepareMemberHome(ctx context.Context, _ []string) (context.Context, func(), error) {
	return ctx, func() {}, nil
}

func (s *toolSession) prepareExecHome(ctx context.Context, env []string) (context.Context, []string, func(), error) {
	return ctx, env, func() {}, nil
}
