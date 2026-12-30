package protocol

import (
	"reflect"
	"testing"
)

func mp(cli, model, effort string) *IdentityModel {
	return &IdentityModel{CLI: cli, Model: model, Effort: effort}
}

// The four §4.2 tiers resolve by strict specificity: a set field in a more
// specific tier wins, an unset field inherits downward, and the most
// general fallback applies only where nothing above it set anything.
func TestResolveTieredModelFourTierPriority(t *testing.T) {
	global := mp("codex", "gpt-5.4", "high")
	runner := mp("", "codex-mini", "")   // Runner default: model only
	project := mp("pi", "", "")          // project fallback: CLI switch
	identity := mp("", "", "low")        // specific identity: effort only
	got := ResolveTieredModel(global, runner, project, identity)
	want := mp("pi", "", "low") // CLI switch in project drops runner's model
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
}

// A same-CLI, more specific tier inherits the less specific model/effort.
func TestResolveTieredModelSameCLIInherits(t *testing.T) {
	got := ResolveTieredModel(
		mp("codex", "gpt-5.4", "high"),
		mp("", "", ""),            // empty Runner layer inherits
		mp("", "codex-mini", ""),  // project keeps the CLI, swaps model
		mp("", "", "low"),         // identity effort only
	)
	want := mp("codex", "codex-mini", "low")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
}

// An explicit CLI switch in any tier drops the old CLI's model and effort;
// the identity's full switch stands alone.
func TestResolveTieredModelCLISwitchDropsOldCLIModel(t *testing.T) {
	got := ResolveTieredModel(
		mp("claude", "claude-sonnet-4-6", "medium"),
		mp("", "", ""),
		mp("", "", ""),
		mp("codex", "", ""),
	)
	want := mp("codex", "", "")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
}

// Nil layers inherit downward; all-nil resolves to nil; the general
// fallback applies when every more specific layer is empty.
func TestResolveTieredModelNilAndFallback(t *testing.T) {
	if got := ResolveTieredModel(); got != nil {
		t.Fatalf("no tiers: got %+v want nil", got)
	}
	if got := ResolveTieredModel(nil, nil, nil, nil); got != nil {
		t.Fatalf("all nil: got %+v want nil", got)
	}
	got := ResolveTieredModel(mp("pi", "zai-coding-cn/glm-5.3", "high"), nil, nil, nil)
	if !reflect.DeepEqual(got, mp("pi", "zai-coding-cn/glm-5.3", "high")) {
		t.Fatalf("global only: got %+v", got)
	}
}

// The fold must not alias caller inputs: mutating the result leaves the
// tiers untouched.
func TestResolveTieredModelNoAliasing(t *testing.T) {
	global := mp("codex", "gpt-5.4", "")
	got := ResolveTieredModel(global, mp("", "codex-mini", ""), nil, nil)
	got.Model = "mutated"
	if global.Model != "gpt-5.4" {
		t.Fatalf("global tier mutated: %+v", global)
	}
	if !reflect.DeepEqual(ResolveTieredModel(global, nil, nil, nil), mp("codex", "gpt-5.4", "")) {
		t.Fatalf("fold not repeatable")
	}
}

// ResolveModelOver must stay byte-for-byte equivalent to the Server's
// historical project-over-global rule, including the CLI-switch branch.
func TestResolveModelOverMatchesHistoricalServerRule(t *testing.T) {
	cases := []struct{ base, over, want *IdentityModel }{
		{nil, nil, nil},
		{mp("codex", "gpt-5.4", ""), nil, mp("codex", "gpt-5.4", "")},
		{nil, mp("pi", "glm", ""), mp("pi", "glm", "")},
		{mp("codex", "gpt", "high"), mp("codex", "", ""), mp("codex", "gpt", "high")},
		{mp("codex", "gpt", "high"), mp("codex", "gpt-mini", "low"), mp("codex", "gpt-mini", "low")},
		{mp("codex", "gpt", "high"), mp("pi", "", ""), mp("pi", "", "")},
		{mp("codex", "gpt", "high"), mp("pi", "glm", "low"), mp("pi", "glm", "low")},
	}
	for i, c := range cases {
		if got := ResolveModelOver(c.base, c.over); !reflect.DeepEqual(got, c.want) {
			t.Fatalf("case %d: got %+v want %+v", i, got, c.want)
		}
	}
}
