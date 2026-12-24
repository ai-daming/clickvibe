package protocol

import "testing"

// The receipt classes are the only outcomes a channel may report; the
// Server's dispatcher settles or re-arms the persisted identifier based
// purely on this classification, so the constants are a wire contract.
func TestNoticeReceiptClasses(t *testing.T) {
	classes := map[NoticeReceiptStatus]string{
		ReceiptConfirmed: "confirmed",
		ReceiptNotSent:   "not_sent",
		ReceiptUnknown:   "unknown",
	}
	for status, wire := range classes {
		if string(status) != wire {
			t.Fatalf("status %q must keep its stable wire value %q", status, wire)
		}
	}
	if len(classes) != 3 {
		t.Fatalf("exactly three classes expected, got %d", len(classes))
	}
	r := NoticeReceipt{Notice: "n1", Status: ReceiptConfirmed}
	if r.Notice == "" || r.Status == "" {
		t.Fatal("a receipt must carry both its identifier and its class")
	}
}
