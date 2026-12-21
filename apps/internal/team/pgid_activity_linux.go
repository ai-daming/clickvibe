//go:build linux

package team

import (
	"os"
	"path/filepath"
	"strconv"
	"time"
)

func sampleProcessTree(rootPID int) (map[int]time.Duration, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	samples := make([]procSample, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue
		}
		if s, ok := parseProcStat(data); ok {
			samples = append(samples, s)
		}
	}
	return selectProcessTree(samples, rootPID), nil
}
