package dialog

import "testing"

// TestRequestAssociatedIssues pins the #952 wave-1 shared evidence input
// contract: dedupe, empty-entry drop, order preservation, and the zero /
// legacy shapes.
func TestRequestAssociatedIssues(t *testing.T) {
	if got := (Request{}).AssociatedIssues(); got != nil {
		t.Fatalf("零值请求应无关联，得到 %v", got)
	}
	// 旧单工单调用方：一项关联。
	if got := (Request{Issues: []string{"7"}}).AssociatedIssues(); len(got) != 1 || got[0] != "7" {
		t.Fatalf("旧单工单应读作 [7]，得到 %v", got)
	}
	got := (Request{Issues: []string{"21", "", "22", "21", ""}}).AssociatedIssues()
	if len(got) != 2 || got[0] != "21" || got[1] != "22" {
		t.Fatalf("应去重、去空并保序，得到 %v", got)
	}
}
