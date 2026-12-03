package review

import (
	"bytes"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

//go:generate sh ../../../../scripts/sync-embedded-protocols.sh daemon
//go:embed embedded/clickvibe-pr-analyze
var packagedSkills embed.FS

const SkillDir = "clickvibe-pr-analyze"

var skillReference = regexp.MustCompile(`references/[a-zA-Z0-9_-]+\.md`)

// LoadSkill loads the whole reviewer protocol from an explicit override or
// the binary. Once an override is present, every reference must come from it.
func LoadSkill(skillsDir string) (string, error) {
	source, folder, err := reviewerSource(skillsDir)
	if err != nil {
		return "", err
	}
	read := func(name string) ([]byte, error) {
		data, err := readProtocolMarkdown(source, name)
		if err != nil {
			return nil, fmt.Errorf("load reviewer protocol %q: %w", filepath.Join(folder, name), err)
		}
		return data, nil
	}
	protocol, err := read("SKILL.md")
	if err != nil {
		return "", err
	}
	var output strings.Builder
	output.Write(protocol)
	loaded := make(map[string]bool)
	for _, name := range skillReference.FindAllString(string(protocol), -1) {
		if loaded[name] {
			continue
		}
		data, err := read(name)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&output, "\n\n--- %s ---\n%s", name, data)
		loaded[name] = true
	}
	return output.String(), nil
}

func reviewerSource(skillsDir string) (fs.FS, string, error) {
	if skillsDir != "" {
		entries, err := os.ReadDir(skillsDir)
		if err != nil {
			return nil, "", fmt.Errorf("open skills_dir %q: %w", skillsDir, err)
		}
		for _, entry := range entries {
			if entry.Name() == SkillDir {
				dir := filepath.Join(skillsDir, SkillDir)
				if _, err := os.ReadDir(dir); err != nil {
					return nil, "", fmt.Errorf("open reviewer override %q: %w", dir, err)
				}
				return os.DirFS(dir), dir, nil
			}
		}
	}
	const embedded = "embedded/" + SkillDir
	source, err := fs.Sub(packagedSkills, embedded)
	return source, embedded, err
}

func readProtocolMarkdown(source fs.FS, name string) ([]byte, error) {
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
