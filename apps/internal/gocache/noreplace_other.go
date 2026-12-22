//go:build !linux && !darwin

package gocache

import "errors"

// noReplaceSupported reports whether this platform has an atomic
// no-replace move for marker publication. Without one, publication falls
// back to link, which also never replaces an existing entry; the
// momentary two-link state that path can produce is handled by the
// adoption grace in publishMarkerWith.
const noReplaceSupported = false

// renameNoReplace is never called where noReplaceSupported is false.
func renameNoReplace(int, string, string) error {
	return errors.New("no-replace rename is not supported on this platform")
}
