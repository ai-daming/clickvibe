//go:build linux

package team

import (
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
)

func findLinuxMount(mounts []linuxMount, host, box string) (linuxMount, bool) {
	for _, m := range mounts {
		if m.host == host && m.box == box {
			return m, true
		}
	}
	return linuxMount{}, false
}

// TestLinuxMergeMountsRequiredEitherOrder pins required propagation across
// both insertion orders: an optional directory that folds a required child
// is required, and a required child covered by an optional directory
// promotes that directory. Duplicate same-host entries keep the stricter
// required state as well.
func TestLinuxMergeMountsRequiredEitherOrder(t *testing.T) {
	never := func(string) bool { return false }
	const (
		parent     = "/opt/tool"
		child      = "/opt/tool/bin/tool"
		parentHost = "/opt/tool-real"
		childHost  = "/opt/tool-real/bin/tool"
	)
	requiredChild := linuxMount{host: childHost, box: child, dir: false}
	optionalParent := linuxMount{host: parentHost, box: parent, dir: true, optional: true}

	t.Run("required child then optional parent supersedes", func(t *testing.T) {
		out, err := linuxMergeMounts([]linuxMount{requiredChild, optionalParent}, never)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := findLinuxMount(out, childHost, child); ok {
			t.Fatalf("child mount was not superseded: %+v", out)
		}
		m, ok := findLinuxMount(out, parentHost, parent)
		if !ok || m.optional {
			t.Fatalf("parent folding a required child must be required: %+v", out)
		}
	})
	t.Run("optional parent then required child promotes parent", func(t *testing.T) {
		out, err := linuxMergeMounts([]linuxMount{optionalParent, requiredChild}, never)
		if err != nil {
			t.Fatal(err)
		}
		m, ok := findLinuxMount(out, parentHost, parent)
		if !ok || m.optional {
			t.Fatalf("optional parent covering a required child must be promoted: %+v", out)
		}
		if _, ok := findLinuxMount(out, childHost, child); ok {
			t.Fatalf("child mount inside a covered directory must be omitted: %+v", out)
		}
	})
	t.Run("duplicate same host optional then required", func(t *testing.T) {
		optionalChild := linuxMount{host: childHost, box: child, optional: true}
		out, err := linuxMergeMounts([]linuxMount{optionalChild, requiredChild}, never)
		if err != nil {
			t.Fatal(err)
		}
		if m, ok := findLinuxMount(out, childHost, child); !ok || m.optional {
			t.Fatalf("required duplicate must promote optional mount: %+v", out)
		}
	})
	t.Run("duplicate same host required then optional stays required", func(t *testing.T) {
		optionalChild := linuxMount{host: childHost, box: child, optional: true}
		out, err := linuxMergeMounts([]linuxMount{requiredChild, optionalChild}, never)
		if err != nil {
			t.Fatal(err)
		}
		if m, ok := findLinuxMount(out, childHost, child); !ok || m.optional {
			t.Fatalf("optional duplicate must not downgrade required mount: %+v", out)
		}
	})
}

// TestLinuxRequiredLinkPromotion pins that a required link never becomes
// skippable: its optional target is promoted, and its own Optional stays
// false, while opportunistic links keep their own state.
func TestLinuxRequiredLinkPromotion(t *testing.T) {
	const (
		target = "/opt/tool/bin/tool"
		link   = "/opt/bin/tool"
	)
	optionalTarget := linuxMount{host: target, box: target, optional: true}
	requiredLink := procenv.SandboxLink{Link: link, Target: target}
	optionalLink := procenv.SandboxLink{Link: link, Target: target, Optional: true}

	t.Run("required link promotes exact optional target", func(t *testing.T) {
		merged := []linuxMount{optionalTarget}
		linuxPromoteRequiredLinkTargets("/work", nil, merged, []procenv.SandboxLink{requiredLink})
		if merged[0].optional {
			t.Fatalf("target of a required link must be required: %+v", merged)
		}
	})
	t.Run("required link promotes covering optional directory", func(t *testing.T) {
		merged := []linuxMount{{host: "/opt/tool", box: "/opt/tool", dir: true, optional: true}}
		linuxPromoteRequiredLinkTargets("/work", nil, merged, []procenv.SandboxLink{requiredLink})
		if merged[0].optional {
			t.Fatalf("covering directory of a required link must be required: %+v", merged)
		}
	})
	t.Run("optional link leaves optional target opportunistic", func(t *testing.T) {
		merged := []linuxMount{optionalTarget}
		linuxPromoteRequiredLinkTargets("/work", nil, merged, []procenv.SandboxLink{optionalLink})
		if !merged[0].optional {
			t.Fatalf("optional link must not promote its target: %+v", merged)
		}
	})
	t.Run("required link already covered by required mount does not widen parent", func(t *testing.T) {
		merged := []linuxMount{
			{host: "/opt/tool", box: "/opt/tool", dir: true, optional: true},
			{host: target, box: target},
		}
		linuxPromoteRequiredLinkTargets("/work", nil, merged, []procenv.SandboxLink{requiredLink})
		if !merged[0].optional {
			t.Fatalf("optional parent unrelated to required target coverage was promoted: %+v", merged)
		}
	})
	t.Run("required link cannot become optional through its target", func(t *testing.T) {
		merged := []linuxMount{optionalTarget}
		if linuxSymlinkOptional(requiredLink, "/work", nil, merged, target) {
			t.Fatal("required link must not be marked optional when target mount is optional")
		}
		if !linuxSymlinkOptional(optionalLink, "/work", nil, merged, target) {
			t.Fatal("optional link with optional target must stay optional")
		}
		if linuxSymlinkOptional(optionalLink, "/work", nil, []linuxMount{{host: target, box: target}}, target) {
			t.Fatal("optional link with required target need not be optional")
		}
	})
}
