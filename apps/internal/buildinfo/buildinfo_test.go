package buildinfo

import (
	"bytes"
	"testing"
)

func TestPrintVersion(t *testing.T) {
	t.Run("custom version", func(t *testing.T) {
		orig := Version
		Version = "v1.2.3"
		defer func() { Version = orig }()
		var out bytes.Buffer
		if !PrintVersion([]string{"-version"}, &out) {
			t.Fatal("PrintVersion(-version) = false, want true")
		}
		if got := out.String(); got != "v1.2.3\n" {
			t.Fatalf("output = %q, want %q", got, "v1.2.3\n")
		}
	})
	t.Run("no args", func(t *testing.T) {
		var out bytes.Buffer
		if PrintVersion(nil, &out) {
			t.Fatal("PrintVersion(nil) = true, want false")
		}
		if out.Len() != 0 {
			t.Fatalf("output = %q, want empty", out.String())
		}
	})
	t.Run("normal startup flag", func(t *testing.T) {
		var out bytes.Buffer
		if PrintVersion([]string{"-config", "server.json"}, &out) {
			t.Fatal("PrintVersion(-config ...) = true, want false")
		}
		if out.Len() != 0 {
			t.Fatalf("output = %q, want empty", out.String())
		}
	})
	t.Run("version mixed with extra args", func(t *testing.T) {
		var out bytes.Buffer
		if PrintVersion([]string{"-version", "extra"}, &out) {
			t.Fatal("PrintVersion(-version extra) = true, want false")
		}
		if out.Len() != 0 {
			t.Fatalf("output = %q, want empty", out.String())
		}
	})
	t.Run("subcommand", func(t *testing.T) {
		var out bytes.Buffer
		if PrintVersion([]string{"backup", "-dest", "d"}, &out) {
			t.Fatal("PrintVersion(backup ...) = true, want false")
		}
		if out.Len() != 0 {
			t.Fatalf("output = %q, want empty", out.String())
		}
	})
}
