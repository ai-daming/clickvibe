package node

import (
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestTeamResources(t *testing.T) {
	c := Config{Server: "http://localhost", Runtime: t.TempDir(), Models: p.Models{Lead: []string{"lead"}, Reviewer: []string{"review"}, Worker: []string{"worker"}}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := c.prepareTeamPool(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{-1, 6 * 1024 * 6} {
		c.MemoryPoolMiB = size
		c.Capacity = 6
		err := c.Validate()
		if (err != nil) != (size < 0) {
			t.Fatalf("size %d: %v", size, err)
		}
	}
}
