package intake

import (
	"fmt"
	"strings"
	"unicode"
)

// Per-artifact delivery states persisted alongside each registered
// artifact. The initial state is ArtifactPending.
const (
	ArtifactPending   = "pending"
	ArtifactDelivered = "delivered"
	ArtifactFailed    = "failed"
	ArtifactUnknown   = "unknown"
)

// validReceiptMessageID accepts a nonblank, bounded message ID free of
// whitespace and control characters.
func validReceiptMessageID(id string) bool {
	if id == "" || len(id) > maxIDLen {
		return false
	}
	return !strings.ContainsFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}

// ApplyArtifactReceipt merges one delivery receipt into the persisted
// per-artifact state. The caller has already selected the artifact by its
// artifact_id; this function only transitions the state and message ID.
//
// Rules:
//   - a delivered receipt requires a nonblank, bounded message ID; failed
//     and unknown receipts must not carry one
//   - the same receipt is idempotent
//   - delivered never regresses to failed/unknown and never changes its ID
//   - unknown may settle to failed or delivered
//   - failed may move to delivered (after a resend) or unknown
//
// An empty current state is treated as the initial pending state. On
// error the original state and message ID are returned unchanged and the
// error wraps ErrInvalid with a static cause.
func ApplyArtifactReceipt(currentState, currentMessageID, deliveryState, deliveredMessageID string) (string, string, error) {
	if currentState != ArtifactDelivered && currentMessageID != "" {
		return currentState, currentMessageID, errArtifactReceipt("only a delivered artifact carries a message id")
	}
	switch deliveryState {
	case ArtifactDelivered:
		if !validReceiptMessageID(deliveredMessageID) {
			return currentState, currentMessageID, errArtifactReceipt("delivered receipt requires a nonblank message id")
		}
	case ArtifactFailed, ArtifactUnknown:
		if deliveredMessageID != "" {
			return currentState, currentMessageID, errArtifactReceipt("failed or unknown receipt must not carry a message id")
		}
	default:
		return currentState, currentMessageID, errArtifactReceipt("delivery state is not a valid receipt kind")
	}
	switch currentState {
	case "", ArtifactPending:
		return deliveryState, deliveredMessageID, nil
	case ArtifactDelivered:
		if deliveryState == ArtifactDelivered && deliveredMessageID == currentMessageID {
			return currentState, currentMessageID, nil
		}
		return currentState, currentMessageID, errArtifactReceipt("a delivered artifact only accepts its own delivered receipt")
	case ArtifactFailed, ArtifactUnknown:
		if deliveryState == currentState {
			return currentState, currentMessageID, nil
		}
		return deliveryState, deliveredMessageID, nil
	default:
		return currentState, currentMessageID, errArtifactReceipt("current artifact state is not a valid receipt state")
	}
}

func errArtifactReceipt(cause string) error {
	return fmt.Errorf("%w: artifact receipt: %s", ErrInvalid, cause)
}
