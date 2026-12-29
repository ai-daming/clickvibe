// Lead re-verification fixtures (round of 673f0f8b): three Node scripts
// that all exit 0 on a non-win32 host — an earlier matched else-if branch,
// a braceless if(false) guarding the next statement, and a throw recovered
// by a local catch. None of them proves an os=win32 hard condition: the
// first two never execute their guard on the selected path, the third does
// not terminate on mismatch because the catch recovers it.
package checkenv

import (
	"context"
	"testing"
)

// runLeadEntry resolves one entry.mjs with the given argv and asserts that
// no hard platform fact was produced.
func runLeadEntry(t *testing.T, script string, args ...string) *Snapshot {
	t.Helper()
	s := Resolve(context.Background(), &mapReader{files: map[string]string{"entry.mjs": script}}, []Entry{
		{Index: 0, Argv: append([]string{"node", "entry.mjs"}, args...), Dir: "."},
	})
	for _, f := range s.Facts {
		if f.Tool == "platform" && f.Kind == FactHard {
			t.Fatalf("unexpected platform fact %+v", f)
		}
	}
	return &s
}

// The second branch of an else-if chain is dead once the first member is
// provably matched by the entry's argv: the platform guard inside it is
// never on the entry's path.
func TestLeadControlFlow(t *testing.T) {
	t.Run("earlier-else-if-branch", func(t *testing.T) {
		runLeadEntry(t, `const command = process.argv[2];
if (command === "package") {
  console.log("selected");
} else if (command === "package") {
  if (process.platform !== "win32") throw new Error("platform");
}
`, "package")
	})

	// A braceless guard scopes exactly its next significant statement:
	// if(false) makes that statement provably dead, so the platform guard
	// inside it yields nothing.
	t.Run("braceless-condition", func(t *testing.T) {
		runLeadEntry(t, `if (false)
  if (process.platform !== "win32") throw new Error("platform");
`)
	})

	// A throw recovered by a local catch clause does not terminate on
	// mismatch: the guard stays an explicit unknown, never a hard fact.
	t.Run("caught-throw", func(t *testing.T) {
		s := runLeadEntry(t, `try {
  if (process.platform !== "win32") throw new Error("platform");
} catch (error) {
  console.log("recovered");
}
`)
		found := false
		for _, u := range s.Unknowns {
			if u.Cause == UnknownUnparsed && u.Tool == "platform" && u.Origin.File == "entry.mjs" {
				found = true
			}
		}
		if !found {
			t.Fatalf("caught guard must stay an explicit unknown, got %+v", s.Unknowns)
		}
	})

	// Positive control: the same guard, matched by argv, on a proven path,
	// with an uncaught terminating throw, stays hard (recognition is
	// narrowed, not removed).
	t.Run("positive-proven-guard-stays-hard", func(t *testing.T) {
		s := Resolve(context.Background(), &mapReader{files: map[string]string{"entry.mjs": `const command = process.argv[2];
if (command === "package") {
  if (process.platform !== "win32") throw new Error("platform");
}
`}}, []Entry{
			{Index: 0, Argv: []string{"node", "entry.mjs", "package"}, Dir: "."},
		})
		found := false
		for _, f := range s.Facts {
			if f.Kind == FactHard && f.Tool == "platform" && f.Constraint == "os=win32" {
				found = true
			}
		}
		if !found {
			t.Fatalf("proven terminating guard must stay hard, got %+v", s.Facts)
		}
	})
}
