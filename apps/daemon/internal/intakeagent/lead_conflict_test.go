package intakeagent

import (
	"context"
	"strings"
	"testing"
)

// The same Lead may revise a proposal. Conflicting requests for external
// actions, however, are an unresolved conversation, never a reason to write.
func TestLeadCompetingOperationsStayInConversation(t *testing.T) {
	req := leadTestRequest()
	req.Actions = []string{"pause", "cancel"}
	result, err := runIntakeResult(t.Context(), func(ctx context.Context) ([]byte, error) {
		for _, name := range []string{"pause", "cancel"} {
			if err := recordTool(ctx, name, []byte("{}")); err != nil {
				return nil, err
			}
		}
		return []byte("已取消"), nil
	}, req)
	if err != nil || result.Action != "" || result.Intent != "" || result.Draft != nil || result.DecisionMessageID != "" || !strings.Contains(result.Reply, "未执行") || strings.Contains(result.Reply, "已取消") {
		t.Fatalf("conflict must request clarification without claiming success: %+v %v", result, err)
	}
}
