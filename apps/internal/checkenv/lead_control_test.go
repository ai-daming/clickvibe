// Lead re-verification fixtures, migrated to #1222: JS source platform
// guards are no longer a fact source at all. Three Node scripts that all
// exit 0 on a non-win32 host — an earlier matched else-if branch, a
// braceless if(false) guarding the next statement, and a throw recovered
// by a local catch — and the once-hard proven terminating guard now all
// yield no platform fact and no unknown: platform routing is judged only
// from declared engines facts at dispatch time (#1022), never guessed from
// script sources (#1222).
package checkenv

import (
	"context"
	"testing"
)

// runLeadEntry resolves one entry.mjs with the given argv and asserts that
// no platform fact and no platform unknown was produced: a custom script's
// platform condition proves nothing statically, so claim and @checks stay
// free of unparsed noise and of wrong blocking.
func runLeadEntry(t *testing.T, script string, args ...string) *Snapshot {
	t.Helper()
	s := Resolve(context.Background(), &mapReader{files: map[string]string{"entry.mjs": script}}, []Entry{
		{Index: 0, Argv: append([]string{"node", "entry.mjs"}, args...), Dir: "."},
	})
	for _, f := range s.Facts {
		if f.Tool == "platform" {
			t.Fatalf("unexpected platform fact %+v", f)
		}
	}
	for _, u := range s.Unknowns {
		if u.Tool == "platform" {
			t.Fatalf("unexpected platform unknown %+v", u)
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
	// mismatch: the guard yields no fact and no unknown — the script runs
	// as configured under the trusted environment (#1222).
	t.Run("caught-throw", func(t *testing.T) {
		runLeadEntry(t, `try {
  if (process.platform !== "win32") throw new Error("platform");
} catch (error) {
  console.log("recovered");
}
`)
	})

	// The once-hard proven terminating guard is retired with the rest of
	// the script-source platform guessing: a terminating throw on a proven
	// path yields no platform fact either — dispatch matching reads the
	// declared engines facts instead (#1222).
	t.Run("proven-terminating-guard-yields-nothing", func(t *testing.T) {
		s := Resolve(context.Background(), &mapReader{files: map[string]string{"entry.mjs": `const command = process.argv[2];
if (command === "package") {
  if (process.platform !== "win32") throw new Error("platform");
}
`}}, []Entry{
			{Index: 0, Argv: []string{"node", "entry.mjs", "package"}, Dir: "."},
		})
		for _, f := range s.Facts {
			if f.Kind == FactHard && f.Tool == "platform" {
				t.Fatalf("script-source platform guessing must stay retired, got %+v", s.Facts)
			}
		}
		for _, u := range s.Unknowns {
			if u.Tool == "platform" {
				t.Fatalf("script-source platform guessing must produce no unknown, got %+v", s.Unknowns)
			}
		}
	})
}
