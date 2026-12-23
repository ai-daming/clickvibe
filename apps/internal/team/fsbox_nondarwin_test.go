//go:build !darwin

package team

func nestedSandboxDenied() bool { return false }
