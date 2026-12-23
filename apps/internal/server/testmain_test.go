// Under -race the suite performs tens of thousands of external git calls,
// and the package's default slog handler formats and writes one record per
// call through the process-wide log mutex. That serialized Info traffic is
// a large share of the suite's wall time and contention; tests that check
// diagnostics either install their own logger or capture the standard log
// writer (which still receives Warn/Error). Product behaviour is unchanged.
package server

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"log/slog"
	"os"
	"testing"
)

type quietHandler struct{}

func (quietHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelWarn }

func (quietHandler) Handle(_ context.Context, r slog.Record) error {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s %s", r.Level, r.Message)
	r.Attrs(func(a slog.Attr) bool {
		fmt.Fprintf(&b, " %s=%v", a.Key, a.Value)
		return true
	})
	log.Default().Print(b.String())
	return nil
}

func (quietHandler) WithAttrs([]slog.Attr) slog.Handler { return quietHandler{} }
func (quietHandler) WithGroup(string) slog.Handler      { return quietHandler{} }

func TestMain(m *testing.M) {
	prev := slog.Default()
	slog.SetDefault(slog.New(quietHandler{}))
	code := m.Run()
	slog.SetDefault(prev)
	os.Exit(code)
}
