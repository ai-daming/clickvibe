package protocol

// NoticeReceipt is the outcome one channel reports after attempting to
// deliver one owed notice under a stable notification identifier (the
// RequestID of the emitted server comment). It is the shared contract
// between the Server's notification dispatcher and the delivery channels
// (Feishu, Web) for issue #783: the Server persists the identifier before
// emitting, replays the same identifier after a crash-window restart, and
// settles it only based on the receipt's class — never by assuming a send
// succeeded because the callback returned.
type NoticeReceipt struct {
	// Notice is the stable notification identifier the send was bound to.
	// A receipt naming another identifier is discarded, never settled.
	Notice string
	// Status classifies the channel-side outcome; see the constants below.
	Status NoticeReceiptStatus
}

// NoticeReceiptStatus classifies a channel's send outcome into exactly
// three classes the Server can act on without knowing the channel.
type NoticeReceiptStatus string

const (
	// ReceiptConfirmed: the channel's platform accepted the send bound to
	// this identifier. The Server settles the persisted identifier; a
	// replay of the same identifier is suppressed by the channel's own
	// persisted dedup key derived from it.
	ReceiptConfirmed NoticeReceiptStatus = "confirmed"

	// ReceiptNotSent: the channel explicitly did not send — it observed a
	// definite refusal or precondition failure before any platform write
	// (network refused, topic absent, card skipped by a documented rule).
	// Nothing reached the platform, so the Server keeps the persisted
	// identifier armed and a later reconciliation may safely resend under
	// the same identifier.
	ReceiptNotSent NoticeReceiptStatus = "not_sent"

	// ReceiptUnknown: the send's outcome cannot be determined (timeout,
	// connection lost mid-write, platform response unreadable). The
	// fail-safe is no duplicate intervention: the Server keeps the
	// identifier armed for audit and reconciliation, but a resend must not
	// re-trigger the attention round (@) — the channel dedupes on the
	// identifier it may already have consumed.
	ReceiptUnknown NoticeReceiptStatus = "unknown"
)
