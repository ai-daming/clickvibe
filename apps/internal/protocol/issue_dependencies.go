package protocol

import (
	"context"
	"regexp"
)

var dep = regexp.MustCompile(`(?im)^[ \t]*(?:depends-on|dependencies):[ \t]*(.*)$`)
var depID = regexp.MustCompile(`(?:([\w./-]+))?#([\w.-]+)`)

// DeclaredDependencies reads the shared Issue body syntax. Host adapters
// resolve these references into their own storage format.
func DeclaredDependencies(body string) []string {
	var result []string
	for _, m := range dep.FindAllStringSubmatch(body, -1) {
		for _, match := range depID.FindAllStringSubmatch(m[1], -1) {
			result = append(result, match[1]+"#"+match[2])
		}
	}
	return result
}

// IssueDependencyHost verifies the exact native blockers, including closed
// ones. With addMissing, it may establish missing authorized links on
// protected Issues. Hosts that create links atomically only need readback.
type IssueDependencyHost interface {
	SyncIssueDependencies(ctx context.Context, id string, expected []string, requestID string, addMissing bool) error
}
