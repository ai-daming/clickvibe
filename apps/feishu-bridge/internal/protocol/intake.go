// Package protocol resolves the product protocols used for Feishu intake.
package protocol

import (
	"bytes"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

//go:generate sh ../../../../scripts/sync-embedded-protocols.sh feishu-bridge
//go:embed embedded/clickvibe-grill embedded/issue-contract.md
var packagedProtocols embed.FS

const (
	grillPath    = "clickvibe-grill/SKILL.md"
	contractPath = "issue-contract.md"
)

type Intake struct {
	Grill    string
	Contract string
}

// LoadIntake selects each asset independently. A present override must be
// readable; only absent assets fall back to the embedded version.
func LoadIntake(skillsDir string) (Intake, error) {
	overrides := make(map[string]bool)
	if skillsDir != "" {
		entries, err := os.ReadDir(skillsDir)
		if err != nil {
			return Intake{}, fmt.Errorf("open skills_dir %q: %w", skillsDir, err)
		}
		for _, entry := range entries {
			overrides[entry.Name()] = true
		}
		if overrides["clickvibe-grill"] {
			dir := filepath.Join(skillsDir, "clickvibe-grill")
			if _, err := os.ReadDir(dir); err != nil {
				return Intake{}, fmt.Errorf("open Grill override %q: %w", dir, err)
			}
		}
	}
	read := func(name string) (string, error) {
		anchor, _, _ := strings.Cut(name, "/")
		source, folder := fs.FS(packagedProtocols), ""
		if overrides[anchor] {
			source, folder = os.DirFS(skillsDir), skillsDir
		} else {
			name = "embedded/" + name
		}
		data, err := readMarkdown(source, name)
		if err != nil {
			return "", fmt.Errorf("load intake protocol %q: %w", filepath.Join(folder, name), err)
		}
		return string(data), nil
	}
	grill, err := read(grillPath)
	if err != nil {
		return Intake{}, err
	}
	contract, err := read(contractPath)
	if err != nil {
		return Intake{}, err
	}
	return Intake{Grill: grill, Contract: contract}, nil
}

func readMarkdown(source fs.FS, name string) ([]byte, error) {
	info, err := fs.Stat(source, name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("expected a regular Markdown file")
	}
	data, err := fs.ReadFile(source, name)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, fmt.Errorf("expected non-empty UTF-8 Markdown")
	}
	return data, nil
}
