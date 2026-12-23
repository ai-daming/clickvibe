//go:build !linux && !darwin && !windows

package team

import (
	"errors"
	"time"
)

func sampleProcessTree(int) (map[int]time.Duration, error) {
	return nil, errors.New("process activity probe unsupported")
}
