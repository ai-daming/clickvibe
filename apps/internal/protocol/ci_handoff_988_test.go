package protocol

import "testing"

// The pending hosted-CI failure binds the reviewed candidate: directly
// when the diagnosis names it, and through the handoff's own queue
// derivation when the failed checks ran on the synthesized candidate. A
// failure of another candidate binds nothing (#988).
func TestHandoffCIBinding(t *testing.T) {
	t.Parallel()
	const origin, synth, other = "1111origin", "2222synth", "3333other"
	bind := func(h *Handoff, cand string) bool { return h.BindsCI(cand) }

	direct := &Handoff{CI: &CIDiagnosis{Head: origin, Failed: []CIFailure{{Job: "ci/go"}}}}
	if !bind(direct, origin) || bind(direct, synth) || bind(direct, other) || bind(direct, "") {
		t.Fatalf("a direct diagnosis binds only its own candidate: %+v", direct.CI)
	}
	if direct.CISource() != origin {
		t.Fatalf("a direct diagnosis is its own source: %q", direct.CISource())
	}

	derived := &Handoff{
		Queue: &QueueDerivation{Origin: origin, Synth: synth, OriginBase: "aa", SynthBase: "aa"},
		CI:    &CIDiagnosis{Head: synth, Failed: []CIFailure{{Job: "ci/go"}}},
	}
	if !bind(derived, origin) || !bind(derived, synth) || bind(derived, other) || bind(derived, "") {
		t.Fatalf("a synthesized diagnosis binds its origin through the derivation: %+v", derived)
	}
	if derived.CISource() != origin {
		t.Fatalf("the synthesized diagnosis resolves to the reviewed origin: %q", derived.CISource())
	}

	// A synthesized diagnosis without a recorded derivation stays bound to
	// its own head only; legacy payloads fail closed.
	undocumented := &Handoff{CI: &CIDiagnosis{Head: synth}}
	if bind(undocumented, origin) || !bind(undocumented, synth) {
		t.Fatalf("no derivation means no origin binding: %+v", undocumented)
	}

	// A diagnosis of another candidate never binds anything else, and an
	// empty handoff binds nothing.
	if (&Handoff{CI: &CIDiagnosis{Head: other}}).BindsCI(origin) {
		t.Fatal("another candidate's failure binds nothing")
	}
	if (*Handoff)(nil).BindsCI(origin) || (&Handoff{}).BindsCI(origin) || (&Handoff{CI: &CIDiagnosis{}}).BindsCI(origin) {
		t.Fatal("an empty diagnosis binds nothing")
	}
}
