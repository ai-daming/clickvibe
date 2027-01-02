//go:build !darwin

package procenv

func jvmTempOption(string) string { return "" }
