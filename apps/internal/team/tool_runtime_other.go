//go:build !darwin

package team

import "github.com/ai-daming/clickvibe/apps/internal/execprep"

// Linux discovers host runtime mounts through fsbox.
func SandboxHostToolReads(_ execprep.Selection) []string { return nil }
