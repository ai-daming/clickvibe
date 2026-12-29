package team

// Writable-set derivation for the Team execution-preparation adapter. The
// task-private environment and default-release logic now live in
// internal/execprep; only the Team-specific writable set (which also sees
// the evidence stage dir) stays here.

import "strings"

// toolchainEnvWritable computes the writable set for a composed toolchain
// environment, adding the caller's task tmp when env does not already name
// a TMPDIR (as in direct unit calls). extraWritable names additional
// task-writable directories already decided for this run (the evidence
// stage dir); it is appended verbatim because writableDirs only derives
// directories from recognized environment keys.
func toolchainEnvWritable(env, additions []string, tmp string, extraWritable []string) []string {
	combined := append(append([]string{}, env...), additions...)
	hasTmp := false
	for _, kv := range combined {
		if v, ok := strings.CutPrefix(kv, "TMPDIR="); ok && v != "" {
			hasTmp = true
			break
		}
	}
	if !hasTmp && tmp != "" {
		combined = append(combined, "TMPDIR="+tmp)
	}
	out := writableDirs(combined)
	return append(out, extraWritable...)
}
