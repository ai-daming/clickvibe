//go:build linux

package runner

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// processIdentity reads /proc/<pid>/stat: after the comm field (inside the
// last ')'), fields[0] is state (field 3) and fields[19] is starttime
// (field 22). Combined with the boot ID this is stable across pid reuse.
func processIdentity(_ context.Context, pid int) (procIdentity, error) {
	statRaw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return procIdentity{}, err
	}
	s := string(statRaw)
	i := strings.LastIndex(s, ")")
	if i < 0 {
		return procIdentity{}, fmt.Errorf("runner: malformed /proc/%d/stat", pid)
	}
	fields := strings.Fields(s[i+1:])
	if len(fields) < 20 {
		return procIdentity{}, fmt.Errorf("runner: short /proc/%d/stat", pid)
	}
	bootRaw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return procIdentity{}, err
	}
	return procIdentity{
		alive:  true,
		zombie: fields[0] == "Z",
		marker: "linux/" + strings.TrimSpace(string(bootRaw)) + "/" + fields[19],
	}, nil
}
