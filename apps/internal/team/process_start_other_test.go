//go:build !darwin

package team

import "testing"

func useProcessStartFixtureIfDenied(*testing.T) bool { return false }
