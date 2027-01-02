//go:build darwin

package team

import (
	"os"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// SandboxHostToolReads returns the read-only payload of a selected host
// distribution. Its validated layout bounds access to that distribution.
func SandboxHostToolReads(sel execprep.Selection) []string {
	if sel.Release != "" || !filepath.IsAbs(sel.Entry) {
		return nil
	}
	entry, err := filepath.EvalSymlinks(sel.Entry)
	if err != nil {
		return nil
	}
	switch sel.Tool {
	case toolenv.Go:
		root := filepath.Dir(filepath.Dir(entry))
		if filepath.Dir(entry) != filepath.Join(root, "bin") {
			return nil
		}
		version, err := os.Lstat(filepath.Join(root, "VERSION"))
		if err != nil || !version.Mode().IsRegular() {
			return nil
		}
		for _, sub := range []string{"src", "pkg/tool"} {
			if info, err := os.Lstat(filepath.Join(root, sub)); err != nil || !info.IsDir() {
				return nil
			}
		}
		return []string{sel.Entry, root}
	case toolenv.Node:
		if bin := nodeLauncherBinDir(sel); bin != "" {
			return hostNodeLauncherReads(sel.Entry, entry, bin)
		}
		return append([]string{sel.Entry}, brewNodeReads(entry)...)
	}
	return nil
}

func hostNodeLauncherReads(alias, entry, bin string) []string {
	reads := []string{alias}
	nodeAlias := filepath.Join(bin, "node")
	if node, err := filepath.EvalSymlinks(nodeAlias); err == nil {
		reads = append(reads, nodeAlias)
		launcher := filepath.Join(filepath.Dir(node), filepath.Base(alias))
		if real, err := filepath.EvalSymlinks(launcher); err == nil && real == entry {
			reads = append(reads, launcher)
		}
		reads = append(reads, brewNodeReads(node)...)
	}
	pkg := filepath.Dir(filepath.Dir(entry))
	if filepath.Base(pkg) == "npm" && filepath.Base(filepath.Dir(pkg)) == "node_modules" &&
		(filepath.Base(entry) == "npm-cli.js" || filepath.Base(entry) == "npx-cli.js") {
		if info, err := os.Lstat(filepath.Join(pkg, "package.json")); err == nil && info.Mode().IsRegular() {
			reads = append(reads, pkg)
		}
	}
	return reads
}
