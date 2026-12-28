package checkenv

// F2 regression (issue #1020 round 3 review): the subshell boundary is
// one unified enter/exit rule, not per-layout branches. A group that
// opens and closes on the same line is scoped inline whatever its inner
// spacing; a group that spans several lines keeps the child scope until
// its `)`; both must restore the caller's directory afterwards, so the
// later commands resolve the caller-directory go.mod, never the
// subshell's.

import (
	"context"
	"testing"
)

func TestResolveShellInlineSubshell(t *testing.T) {
	for _, line := range []string{
		"( cd web && npm ci )", // the reviewed blocker shape
		"(cd web && npm ci)",   // no-space equivalent
	} {
		build := "#!/bin/sh\n" + line + "\ngo build ./cmd/x\n"
		files := map[string]string{
			"apps/build.sh":              build,
			"apps/go.mod":                "module x\n\ngo 1.27.4\n",
			"apps/web/go.mod":            "module y\n\ngo 1.26.0\n",
			"apps/web/.node-version":     "24.0.0\n",
			"apps/web/package-lock.json": `{"lockfileVersion":3}`,
		}
		s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
			{Index: 0, Argv: []string{"./build.sh"}, Dir: "apps"},
		})
		// After the inline group closes, go build runs in apps.
		wantFact(t, s, Fact{Kind: FactHard, Tool: "go", Constraint: "1.27.4",
			Origin: Origin{File: "apps/go.mod", Entry: 0}})
		for _, f := range s.Facts {
			if f.Origin.File == "apps/web/go.mod" {
				t.Fatalf("%q: inline subshell cd leaked past `)`: %+v", line, s.Facts)
			}
		}
		// The npm ci inside the group resolves in apps/web.
		wantFact(t, s, Fact{Kind: FactHard, Tool: "node", Constraint: "24.0.0",
			Origin: Origin{File: "apps/web/.node-version", Entry: 0}})
		wantFact(t, s, Fact{Kind: FactHard, Tool: "npm", Constraint: "lockfile apps/web/package-lock.json",
			Origin: Origin{File: "apps/web/package-lock.json", Entry: 0}})
	}

	// The multi-line group sharing its opening line with the first body
	// command is the same scoped shape.
	build := "#!/bin/sh\n( cd web\nnpm ci\n)\ngo build ./cmd/x\n"
	files := map[string]string{
		"apps/build.sh":              build,
		"apps/go.mod":                "module x\n\ngo 1.27.4\n",
		"apps/web/go.mod":            "module y\n\ngo 1.26.0\n",
		"apps/web/.node-version":     "24.0.0\n",
		"apps/web/package-lock.json": `{"lockfileVersion":3}`,
	}
	s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"./build.sh"}, Dir: "apps"},
	})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "go", Constraint: "1.27.4",
		Origin: Origin{File: "apps/go.mod", Entry: 0}})
	for _, f := range s.Facts {
		if f.Origin.File == "apps/web/go.mod" {
			t.Fatalf("multi-line group open line leaked past `)`: %+v", s.Facts)
		}
	}

	// A group with a dynamic cd inside restores the outer unknown state
	// only for the group's own body: the caller's known directory applies
	// again after `)`.
	build = "#!/bin/sh\n( cd \"$SOMEWHERE\" && npm ci )\ngo build ./cmd/x\n"
	files["apps/build.sh"] = build
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"./build.sh"}, Dir: "apps"},
	})
	noFactTool(t, s, "npm")
	noFactTool(t, s, "node")
	wantFact(t, s, Fact{Kind: FactHard, Tool: "go", Constraint: "1.27.4",
		Origin: Origin{File: "apps/go.mod", Entry: 0}})
}

// Nested subshell scope (issue #1020 round 4 review): the group stack is
// carried across lines, so an inner `( ... )` opens and closes its own
// scope and its `)` never pops the outer group — commands after the
// inner close resolve in the outer group's directory, and commands after
// the outer close resolve in the caller's directory.
func TestResolveShellNestedSubshell(t *testing.T) {
	build := "#!/bin/sh\n(\ncd web\n(\ncd nested\n)\ngo build ./cmd/x\n)\ngo build ./cmd/y\n"
	files := map[string]string{
		"apps/build.sh":          build,
		"apps/go.mod":            "module outer\n\ngo 1.27.4\n",
		"apps/web/go.mod":        "module web\n\ngo 1.26.0\n",
		"apps/web/nested/go.mod": "module nested\n\ngo 1.25.0\n",
	}
	s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"./build.sh"}, Dir: "apps"},
	})
	// Inside the inner group the directory is apps/web/nested; after the
	// inner close it is apps/web; after the outer close it is apps. The
	// probe shape runs `go build` only after the inner close, so the
	// nested go.mod never yields a fact and neither does the outer one
	// leak into the web scope.
	wantFact(t, s, Fact{Kind: FactHard, Tool: "go", Constraint: "1.26.0",
		Origin: Origin{File: "apps/web/go.mod", Entry: 0}})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "go", Constraint: "1.27.4",
		Origin: Origin{File: "apps/go.mod", Entry: 0}})
	// Exactly one go fact per directory: no leaked duplicates.
	seen := map[string]int{}
	for _, f := range s.Facts {
		if f.Tool == "go" {
			seen[f.Origin.File]++
		}
	}
	for file, n := range seen {
		if n != 1 {
			t.Fatalf("go fact from %s reported %d times: %+v", file, n, s.Facts)
		}
	}
	if len(seen) != 2 {
		t.Fatalf("unexpected go fact set: %+v", s.Facts)
	}

	// A command inside the inner group resolves in its own directory:
	// the inner scope is real, not merely pass-through.
	build = "#!/bin/sh\n(\ncd web\n(\ncd nested\ngo build ./cmd/n\n)\ngo build ./cmd/x\n)\ngo build ./cmd/y\n"
	files["apps/build.sh"] = build
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"./build.sh"}, Dir: "apps"},
	})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "go", Constraint: "1.25.0",
		Origin: Origin{File: "apps/web/nested/go.mod", Entry: 0}})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "go", Constraint: "1.26.0",
		Origin: Origin{File: "apps/web/go.mod", Entry: 0}})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "go", Constraint: "1.27.4",
		Origin: Origin{File: "apps/go.mod", Entry: 0}})
}
