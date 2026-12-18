package protocol

import "context"

// Source exposes one immutable project snapshot. Models supply no project or ref.
type Source interface {
	Files(ctx context.Context, filter string) (string, error)
	Search(ctx context.Context, query string) (string, error)
	Read(ctx context.Context, path string, start int) (string, error)
}
