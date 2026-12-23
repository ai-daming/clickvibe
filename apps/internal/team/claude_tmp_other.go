//go:build !darwin

package team

func claudeScratch([]string) (string, error) { return "", nil }
