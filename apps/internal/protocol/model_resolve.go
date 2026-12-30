package protocol

// Issue #1082 wave 1: the shared, ordered model-resolution fold. Every
// tiered model configuration (the design's §4.2 layers: project identity >
// project fallback > Runner default > global fallback) resolves by folding
// tiers over each other with one rule set, so every consumer shares one
// fact source instead of re-implementing priority per layer.
//
// The rule set is exactly the Server's existing project-over-global
// behavior (identity_ops.go's resolveEffectiveModel, which now delegates
// here): a more specific tier's set fields win, an unset field inherits the
// next layer down, and an explicit CLI switch starts from the new CLI — its
// model and effort are never inherited from the old CLI, because model
// names and effort vocabulary belong to the CLI that chose them. Reusing
// IdentityModel everywhere keeps one concept for one business fact.

// ResolveModelOver merges one more-specific tier (`over`) over one
// less-specific tier (`base`) and returns the resolved preference. Nil
// pointers read as "this layer sets nothing". The returned value never
// aliases either input.
func ResolveModelOver(base, over *IdentityModel) *IdentityModel {
	if over == nil {
		if base == nil {
			return nil
		}
		cp := *base
		return &cp
	}
	out := IdentityModel{}
	if over.CLI != "" && (base == nil || over.CLI != base.CLI) {
		// Explicit CLI switch: no model/effort inheritance from the old CLI.
		out.CLI = over.CLI
		out.Model = over.Model
		out.Effort = over.Effort
		return &out
	}
	if base != nil {
		out = *base
	}
	if over.CLI != "" {
		out.CLI = over.CLI
	}
	if over.Model != "" {
		out.Model = over.Model
	}
	if over.Effort != "" {
		out.Effort = over.Effort
	}
	return &out
}

// ResolveTieredModel resolves an ordered list of model tiers, least
// specific first, into the effective preference. The caller passes tiers
// from most general to most specific — for the design's §4.2 priority
// `项目内具体身份 > 项目兜底 > Runner 默认 > 全局兜底`:
//
//	ResolveTieredModel(global, runnerDefault, projectFallback, projectIdentity)
//
// Any tier may be nil (that layer sets nothing and inherits downward). The
// fold is deterministic: later (more specific) set fields win, unset
// fields inherit, and a CLI switch in any tier drops the model and effort
// inherited from the previous CLI. The result is nil only when every tier
// is nil.
func ResolveTieredModel(tiers ...*IdentityModel) *IdentityModel {
	var out *IdentityModel
	for _, t := range tiers {
		out = ResolveModelOver(out, t)
	}
	return out
}
