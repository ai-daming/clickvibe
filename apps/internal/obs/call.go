package obs

import (
	"context"
	"crypto/rand"
	"log/slog"
	"time"
)

type requestKey struct{}

// Request gives nested external calls the same server-generated identifier.
// Never trust a caller-supplied request id as a public log field.
func Request(ctx context.Context) (context.Context, string) {
	id := rand.Text()
	return context.WithValue(ctx, requestKey{}, id), id
}

// External receives the operation name and process result only. Command
// arguments, standard streams and request payloads can carry private text.
func External(ctx context.Context, phase, project string, start time.Time, err error, fields ...any) {
	args := []any{"phase", phase, "duration_ms", time.Since(start).Milliseconds()}
	args = append(args, fields...)
	if project != "" {
		args = append(args, "project", project)
	}
	if id, ok := ctx.Value(requestKey{}).(string); ok {
		args = append(args, "req_id", id)
	}
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		slog.Error("external call", append(args, "err", err)...)
		return
	}
	slog.Info("external call", args...)
}
