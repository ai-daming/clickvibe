// Task service isolation: the project schema declares a set of
// task-scoped container services and the checks marker that opts a check
// into running inside them. This file owns the declaration, its strict
// decode and its validation; the Runner owns the actual container work.
package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// ServiceCheckMarker is the checks argv head that opts one configured
// check into task service isolation: ["@services", "<check-image>",
// "<program>", ...] makes the Runner run <program> on <check-image>
// inside the task's declared service set, overriding the image
// entrypoint. Everything after the marker is exactly the argv the
// container executes.
const ServiceCheckMarker = "@services"

// Service declares one task-scoped container service. The map key in
// Project.Services is the DNS alias the task network exposes. A service
// gets no host paths, no privileged mode and no other runtime escape:
// everything it may reach is what this struct declares, and the strict
// decode refuses every undeclared field.
type Service struct {
	Image       string            `json:"image"`
	Env         map[string]string `json:"env,omitempty"`
	Command     []string          `json:"command,omitempty"`     // argv overriding the image CMD
	Healthcheck []string          `json:"healthcheck,omitempty"` // argv executed inside the container
}

// UnmarshalJSON applies the same closed set of controls to configuration
// loading, persisted jobs and execution transport.
func (s *Service) UnmarshalJSON(data []byte) error {
	type fields Service
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var value *fields
	if err := dec.Decode(&value); err != nil {
		return err
	}
	if value == nil {
		return errors.New("service declaration must be an object")
	}
	*s = Service(*value)
	return nil
}

// imageRefPattern matches the common container image reference forms: an
// optional registry host with optional port, repository path components,
// an optional tag and an optional sha256 digest. It deliberately accepts
// fewer shapes than the full reference grammar allows; anything it
// refuses is either unsafe or non-canonical.
var imageRefPattern = regexp.MustCompile(
	`^[a-z0-9][a-z0-9._-]*` + // registry host or first path component
		`(?::[0-9]+)?` + // optional registry port
		`(/[a-z0-9._-]+)*` + // optional repository path components
		`(:[A-Za-z0-9][A-Za-z0-9._-]{0,127})?` + // optional tag
		`(@sha256:[0-9a-f]{64})?$`) // optional digest

// validImageRef reports whether s safely names one container image: no
// whitespace, control characters or NUL, no leading "-" (a container
// runtime CLI would parse it as an option), and a well-formed
// host/path[:tag][@digest] shape.
func validImageRef(s string) bool {
	return len(s) > 0 && len(s) <= 512 && !strings.HasPrefix(s, "-") && imageRefPattern.MatchString(s)
}

// validServiceName reports whether name is usable as the DNS alias the
// task network exposes: a single RFC 1123 label — 1–63 lowercase
// alphanumerics with inner hyphens. No other alias can be declared.
func validServiceName(name string) bool {
	if len(name) == 0 || len(name) > 63 || name[0] == '-' || name[len(name)-1] == '-' {
		return false
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// validEnvKey reports whether key is a safe environment variable name:
// [A-Za-z_][A-Za-z0-9_]*, bounded. A key that starts with "-" would be
// parsed as an option by the container runtime CLI and one carrying "="
// would split the assignment.
func validEnvKey(key string) bool {
	if len(key) == 0 || len(key) > 128 {
		return false
	}
	for i, c := range key {
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c == '_':
		case i > 0 && c >= '0' && c <= '9':
		default:
			return false
		}
	}
	return true
}

// maxServiceArgElement bounds one Command/Healthcheck/marker argv element.
const maxServiceArgElement = 4096

// validServiceArgv checks the argv the Runner passes into the container:
// the executable is nonempty when present, and every element is NUL-free
// and bounded. Empty arguments can be meaningful to the program.
func validServiceArgv(argv []string) error {
	for i, arg := range argv {
		if i == 0 && arg == "" {
			return errors.New("empty executable")
		}
		if strings.ContainsRune(arg, 0) {
			return errors.New("argument contains NUL")
		}
		if len(arg) > maxServiceArgElement {
			return fmt.Errorf("argument exceeds %d bytes", maxServiceArgElement)
		}
	}
	return nil
}

// ValidateServices checks the project's task service declaration and its
// use by the configured checks:
//
//   - every service name is a DNS label, its image is well formed, its env
//     keys are safe names, and its command and healthcheck argv carry no
//     NUL or oversized elements;
//   - a checks entry with the ServiceCheckMarker head names a well-formed
//     check image and program, the project declares at least one service,
//     and — the other direction — a project that declares services has at
//     least one marked check, because a declaration no check uses would
//     silently never run;
//   - the marker is never combined with CheckEvidence: evidence plan and
//     results use the project checkout's separate filesystem semantics,
//     which service isolation does not share, so the combination is
//     refused explicitly instead of silently degraded.
func (p Project) ValidateServices() error {
	for _, name := range slices.Sorted(maps.Keys(p.Services)) {
		svc := p.Services[name]
		if !validServiceName(name) {
			return errors.New("services: name must be a DNS label (lowercase alphanumerics with inner hyphens)")
		}
		if !validImageRef(svc.Image) {
			return fmt.Errorf("services[%s]: invalid image reference", name)
		}
		for _, key := range slices.Sorted(maps.Keys(svc.Env)) {
			if !validEnvKey(key) {
				return fmt.Errorf("services[%s]: invalid env key", name)
			}
			if strings.ContainsRune(svc.Env[key], 0) {
				return fmt.Errorf("services[%s]: env value for %q contains NUL", name, key)
			}
		}
		if err := validServiceArgv(svc.Command); err != nil {
			return fmt.Errorf("services[%s]: command: %w", name, err)
		}
		if err := validServiceArgv(svc.Healthcheck); err != nil {
			return fmt.Errorf("services[%s]: healthcheck: %w", name, err)
		}
	}
	marker := false
	for i, argv := range p.Checks {
		if len(argv) == 0 || argv[0] != ServiceCheckMarker {
			continue
		}
		if _, combined := p.CheckEvidence[i]; combined {
			return fmt.Errorf("checks[%d]: @services marker combined with check_evidence is unsupported: evidence plan and results use the project checkout's filesystem, which service isolation does not share", i)
		}
		if len(argv) < 3 {
			return fmt.Errorf("checks[%d]: @services marker requires a check image and a program", i)
		}
		if !validImageRef(argv[1]) {
			return fmt.Errorf("checks[%d]: @services marker has an invalid check image", i)
		}
		if argv[2] == "" {
			return fmt.Errorf("checks[%d]: @services marker program is empty", i)
		}
		if strings.HasPrefix(argv[2], "-") {
			return fmt.Errorf("checks[%d]: @services marker program must not start with \"-\"", i)
		}
		if err := validServiceArgv(argv[2:]); err != nil {
			return fmt.Errorf("checks[%d]: @services marker program: %w", i, err)
		}
		marker = true
	}
	if marker && len(p.Services) == 0 {
		return errors.New("services: checks use the @services marker but the project declares no services")
	}
	if !marker && len(p.Services) > 0 {
		return errors.New("services: the project declares services but no check uses the @services marker")
	}
	return nil
}
