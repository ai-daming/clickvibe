package worker

import (
	"fmt"
	"path"
	"runtime"
	"strings"
)

func canonicalTargets(files []string) ([]string, error) {
	result := make([]string, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, name := range files {
		if name == "" || name == "." || name == ".." || path.IsAbs(name) || path.Clean(name) != name ||
			strings.HasPrefix(name, "../") || strings.ContainsAny(name, "\\\x00") {
			return nil, fmt.Errorf("invalid repository-relative worker path %q", name)
		}
		for _, component := range strings.Split(name, "/") {
			if strings.EqualFold(component, ".git") {
				return nil, fmt.Errorf("worker path %q refers to Git metadata", name)
			}
		}
		key := comparablePath(name)
		if _, found := seen[key]; !found {
			result = append(result, name)
			seen[key] = struct{}{}
		}
	}
	return result, nil
}

func comparablePath(name string) string {
	if runtime.GOOS == "darwin" {
		return strings.ToLower(name)
	}
	return name
}
