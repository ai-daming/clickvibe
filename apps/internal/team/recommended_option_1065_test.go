package team

import (
	"errors"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #1065: the Lead's recommendation is validated by the shared
// protocol rules before any question is posted.
func TestQuestionRecommendation(t *testing.T) {
	t.Parallel()
	opts, rec, err := questionRecommendation([]string{" 方案 A ", "", "方案 B"}, "方案 B")
	if err != nil || rec != "方案 B" {
		t.Fatalf("valid recommendation rejected: %q %v", rec, err)
	}
	if len(opts) != 2 || opts[0] != "方案 A" || opts[1] != "方案 B" {
		t.Fatalf("options not normalized: %q", opts)
	}
	// A recommendation on a free-form question refuses.
	if _, _, err := questionRecommendation(nil, "方案 A"); !errors.Is(err, protocol.ErrRecommendationInvalid) {
		t.Fatalf("recommendation without options must refuse, got %v", err)
	}
	// A recommendation naming no real choice refuses.
	if _, _, err := questionRecommendation([]string{"方案 A"}, "方案 C"); !errors.Is(err, protocol.ErrRecommendationInvalid) {
		t.Fatalf("out-of-options recommendation must refuse, got %v", err)
	}
	// A legacy ask without a recommendation stays valid.
	opts, rec, err = questionRecommendation([]string{"方案 A"}, "")
	if err != nil || rec != "" || len(opts) != 1 {
		t.Fatalf("legacy ask changed: %q %q %v", opts, rec, err)
	}
}
