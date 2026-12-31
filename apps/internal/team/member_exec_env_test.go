package team

import (
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// TestExecEnvReusesLaunchAssembly pins the cv_exec environment boundary
// (#1164): a session that launched with declared-toolchain assembly runs
// cv_exec under the environment already assembled for that launch — no
// per-command memberEnv re-entry, which would rebuild the base environment
// and silently drop the assembled PATH/JAVA_HOME/GOTOOLCHAIN additions —
// while a session without launch assembly keeps the plain member base
// environment. The stored environment is read-only: every cv_exec call in
// the member returns the same slice.
func TestExecEnvReusesLaunchAssembly(t *testing.T) {
	repo := initRepo(t)
	t.Setenv("TMPDIR", t.TempDir())
	tm := &team{repo: repo, dir: t.TempDir()}
	base, err := tm.memberEnv(&member{id: "w1"})
	if err != nil {
		t.Fatalf("memberEnv: %v", err)
	}
	launch := append(append([]string{}, base...),
		"PATH=/managed/jdk/bin:/managed/python/bin",
		"JAVA_HOME=/managed/jdk",
		"GOTOOLCHAIN=local")
	sels := []execprep.Selection{
		{Tool: toolenv.JDK, Entry: "/managed/jdk/bin/java", Release: "/managed/jdk"},
		{Tool: toolenv.Python, Entry: "/managed/python/bin/python3", Release: "/managed/python"},
	}
	s := &toolSession{team: tm, me: &member{id: "w1"}, memberLaunchEnv: launch, memberLaunchSels: sels}
	env, err := s.execEnv()
	if err != nil {
		t.Fatalf("execEnv: %v", err)
	}
	if !slices.Equal(env, launch) {
		t.Fatalf("execEnv did not return the launch environment verbatim: %v", env)
	}
	env2, err := s.execEnv()
	if err != nil {
		t.Fatalf("second execEnv: %v", err)
	}
	if &env[0] != &env2[0] || !slices.Equal(env2, launch) {
		t.Fatalf("execEnv rebuilt the environment between calls")
	}

	// The launch's selections travel as explicit read grants on the exec
	// context, composing with the command's own selections.
	execCtx := withMemberToolReadGrants(s.withWorkspaceHistory(t.Context()), s.memberLaunchSels)
	grants := toolReadGrants(execCtx)
	mounts := sandboxReadOnlyFromContext(execCtx)
	for _, want := range []string{"/managed/jdk", "/managed/python"} {
		if !slices.Contains(grants, want) {
			t.Fatalf("exec context grants miss selected release %s: %v", want, grants)
		}
		if !slices.Contains(mounts, want) {
			t.Fatalf("exec context exact mounts miss selected release %s: %v", want, mounts)
		}
	}

	// A session without launch assembly keeps the plain member base env.
	fall := &toolSession{team: tm, me: &member{id: "w1"}}
	env3, err := fall.execEnv()
	if err != nil {
		t.Fatalf("fallback execEnv: %v", err)
	}
	if !slices.Equal(env3, base) {
		t.Fatalf("fallback execEnv did not return the member base environment")
	}
}

// TestMemberAssemblyFactsSurviveNoteCap pins that the sandbox environment
// facts are always observable: a flood of per-family diagnostics up to and
// past the cap can never squeeze the Docker boundary fact out of the notes.
func TestMemberAssemblyFactsSurviveNoteCap(t *testing.T) {
	var asm memberAssembly
	asm.close = func() {}
	for i := 0; i < maxMemberNotes+3; i++ {
		asm.note("family diagnostic line")
	}
	asm.stateFacts()
	asm.finishStatesOverflow()
	if asm.dropped != 0 {
		t.Fatalf("overflow statement repeated: %d", asm.dropped)
	}
	if len(asm.notes) != maxMemberNotes+1+len(sandboxEnvironmentFacts()) {
		t.Fatalf("notes = %d, want cap + facts + one overflow statement", len(asm.notes))
	}
	last := asm.notes[len(asm.notes)-1]
	if !strings.Contains(last, "further diagnostics omitted") {
		t.Fatalf("overflow statement missing after the facts: %q", last)
	}
	for _, fact := range sandboxEnvironmentFacts() {
		found := false
		for _, n := range asm.notes {
			if n == memberNote(fact) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("sandbox environment fact squeezed out by the diagnostics cap: %q", fact)
		}
	}
}
