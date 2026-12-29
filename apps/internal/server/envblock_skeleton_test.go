package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The #1027 skeleton keeps every existing behavior: the projection hook
// stays nil (JSON unchanged) and the re-verify seam fails without touching
// any state until a downstream implementation replaces it.
func TestEnvBlockSkeletonContract(t *testing.T) {
	var s Server
	it := p.Item{Project: "proj"}
	if got := s.envBlockForItem("proj", p.Issue{ID: "7"}, &it, &decision{}, &lease{}); got != nil {
		t.Fatalf("skeleton projection must stay nil, got %+v", got)
	}
	if strings.Contains(itemJSON(t, it), "env_block") {
		t.Fatal("nil EnvBlock must not change the item JSON")
	}
	if _, err := s.envReverify(context.Background(), p.EnvReverifyRequest{Project: "proj", Issue: "7"}); !errors.Is(err, errEnvReverifyUnavailable) {
		t.Fatalf("re-verify seam must fail with errEnvReverifyUnavailable, got %v", err)
	}
}

func itemJSON(t *testing.T, it p.Item) string {
	t.Helper()
	b, err := json.Marshal(it)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}
