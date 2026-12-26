package protocol

import "errors"

// ErrBodyConflict marks a body-proposal decision whose write-time recheck
// inside Server.Act deterministically refused: the open proposal was already
// handled by another entry, or it was replaced so the submitted token no
// longer names the live proposal. Nothing was written and the refusal is a
// fact, not an uncertainty, so transport layers map it to 409 (refresh and
// re-decide) through errors.Is instead of a generic unknown failure. Errors
// whose write outcome is genuinely unresolved never carry this sentinel.
var ErrBodyConflict = errors.New("body proposal conflict")
