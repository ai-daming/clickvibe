package protocol

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmbeddedProtocolParity(t *testing.T) {
	for name, source := range map[string]string{
		grillPath:    "../../../../skills/" + grillPath,
		contractPath: "../../../../docs/" + contractPath,
	} {
		t.Run(name, func(t *testing.T) {
			original, err := os.ReadFile(source)
			if err != nil {
				t.Fatal(err)
			}
			copy, err := packagedProtocols.ReadFile("embedded/" + name)
			if err != nil || !bytes.Equal(original, copy) {
				t.Fatalf("embedded asset differs from %s: %v; run scripts/sync-embedded-protocols.sh", source, err)
			}
		})
	}
}

func TestLoadIntakeOverrides(t *testing.T) {
	defaults, err := LoadIntake("")
	if err != nil || !strings.Contains(defaults.Grill, "Frontier Decision Protocol") ||
		!strings.Contains(defaults.Contract, "## Problem & Evidence") {
		t.Fatalf("embedded protocols missing or unreadable: %v", err)
	}
	root := t.TempDir()
	if got, err := LoadIntake(root); err != nil || got != defaults {
		t.Fatalf("empty override root did not fall back: %v", err)
	}
	grill := filepath.Join(root, grillPath)
	if err := os.Mkdir(filepath.Dir(grill), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadIntake(root); err == nil || !strings.Contains(err.Error(), grill) {
		t.Fatalf("incomplete override did not report the missing file: %v", err)
	}
	if err := os.WriteFile(grill, []byte("# Custom Grill"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadIntake(root); err != nil || got.Grill != "# Custom Grill" || got.Contract != defaults.Contract {
		t.Fatalf("Grill override and contract fallback failed: %v", err)
	}
	contract := filepath.Join(root, contractPath)
	if err := os.WriteFile(contract, []byte("# Custom contract"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadIntake(root); err != nil || got.Grill != "# Custom Grill" || got.Contract != "# Custom contract" {
		t.Fatalf("paired overrides failed: %v", err)
	}
	if err := os.WriteFile(contract, []byte{0xff}, 0o600); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{root: contract, contract: contract, filepath.Join(root, "missing"): "missing"} {
		if _, err := LoadIntake(path); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("invalid override %s did not report its cause: %v", path, err)
		}
	}
}
