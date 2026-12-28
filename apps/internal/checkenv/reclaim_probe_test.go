package checkenv

// Reclaim probe for Lead acceptance/1020-3dbbd439-reclaim-js.txt: three
// Node fixtures (verbatim from the Lead's file) each run with argv
// `node entry.mjs package`; Resolve must not emit an os=win32 hard fact.
import (
	"context"
	"strings"
	"testing"
)

func runReclaim(t *testing.T, script string) Snapshot {
	t.Helper()
	return Resolve(context.Background(), &mapReader{files: map[string]string{"entry.mjs": script}},
		[]Entry{{Index: 0, Argv: []string{"node", "entry.mjs", "package"}, Dir: "."}})
}

func TestReclaimJSProof(t *testing.T) {
	t.Run("unreachable-branch", func(t *testing.T) {
		s := runReclaim(t, "if (false) {\n  if (process.platform !== \"win32\") throw new Error(\"platform\");\n}\n")
		for _, f := range s.Facts {
			if f.Tool == "platform" && strings.Contains(f.Constraint, "win32") {
				t.Fatalf("unexpected platform fact %+v", f)
			}
		}
	})
	t.Run("block-comment", func(t *testing.T) {
		s := runReclaim(t, "/*\nif (process.platform !== \"win32\") throw new Error(\"platform\");\n*/\n")
		for _, f := range s.Facts {
			if f.Tool == "platform" && strings.Contains(f.Constraint, "win32") {
				t.Fatalf("unexpected platform fact %+v", f)
			}
		}
	})
	t.Run("changed-selector", func(t *testing.T) {
		s := runReclaim(t, "let command = process.argv[2];\ncommand = \"install\";\nif (command === \"package\") {\n  if (process.platform !== \"win32\") throw new Error(\"platform\");\n}\n")
		for _, f := range s.Facts {
			if f.Tool == "platform" && strings.Contains(f.Constraint, "win32") {
				t.Fatalf("unexpected platform fact %+v", f)
			}
		}
	})
}
