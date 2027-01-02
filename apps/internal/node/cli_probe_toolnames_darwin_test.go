//go:build darwin

package node

import (
	"os"
	"path/filepath"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestToolchainInventoryExcludesFakeAliasExes(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"java", "alias-tool"} {
		if err := os.Symlink("/usr/bin/java", filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	scriptFixture(t, filepath.Join(dir, "go"), `echo "go version go1.99 fixture"`)

	res := toolchainResult(t, dir)
	if len(res) != 1 || res[0].State != p.ObservationAvailable {
		t.Fatalf("toolchain = %+v, want one available observation", res)
	}
	if len(res[0].Tools) != 1 || res[0].Tools[0].Name != "go" || res[0].Tools[0].Version != "go version go1.99 fixture" {
		t.Fatalf("tools = %+v, want only go with its version: aliased executables are neither probed nor reported", res[0].Tools)
	}
}
