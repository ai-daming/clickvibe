package checkenv

import (
	"context"
	"testing"
)

func TestResolvePackageJSONEnginesNPMFact(t *testing.T) {
	r := &mapReader{files: map[string]string{
		".node-version": "26.13.0\n",
		"package.json":  `{"packageManager":"npm@11.20.0","engines":{"node":">=26","npm":">=11"}}`,
	}}
	s := Resolve(context.Background(), r, []Entry{{Index: 0, Argv: []string{"npm", "ci"}, Dir: "."}})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "npm", Constraint: ">=11",
		Origin: Origin{File: "package.json", Entry: 0}})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "npm", Constraint: "11.20.0",
		Origin: Origin{File: "package.json", Entry: 0}})
	if len(s.Conflicts) != 0 {
		t.Fatalf("compatible packageManager and engines.npm must not conflict: %+v", s.Conflicts)
	}
}

func TestSharedVersionRangeParseAndMinimum(t *testing.T) {
	for _, tc := range []struct {
		expr     string
		ok       bool
		satisfy  string
		reject   string
		minimals string
	}{
		{">=18 <21", true, "18.0.0", "21.0.0", "18.0.0"},
		{"^20.1.0", true, "20.9.0", "21.0.0", "20.1.0"},
		{"~20.1.2", true, "20.1.9", "20.2.0", "20.1.2"},
		{"~20", true, "20.9.0", "21.0.0", "20.0.0"},
		{"20.x", true, "20.11.1", "21.0.0", "20.0.0"},
		{">20.0.0 <20.5.0", true, "20.1.0", "20.0.0", "20.1.0"},
		{"<21", true, "20.11.1", "21.0.0", "20.0.0"},
		{"=20.11.1", true, "20.11.1", "20.11.0", "20.11.1"},
		{"20.11.1", true, "20.11.1", "20.11.2", "20.11.1"},
		{"20", true, "20.0.0", "20.0.1", "20.0.0"},
		{">=18 || >=20", false, "", "", ""},
		{"lts/iron", false, "", "", ""},
		{"20.0.0-rc.1", false, "", "", ""},
	} {
		r, ok := ParseVersionConstraint(tc.expr)
		if ok != tc.ok {
			t.Fatalf("%q: ok=%v, want %v", tc.expr, ok, tc.ok)
		}
		if !ok {
			continue
		}
		for _, s := range []string{tc.satisfy, tc.reject} {
			v, vok := ParseStableVersion(s)
			if !vok {
				t.Fatalf("fixture version %q did not parse", s)
			}
			if got := r.Satisfies(v); got != (s == tc.satisfy) {
				t.Fatalf("%q satisfies %s = %v, want %v", tc.expr, s, got, s == tc.satisfy)
			}
		}
		min, ok := r.MinimumRelease()
		if !ok || min.String() != tc.minimals {
			t.Fatalf("%q minimum = %v (%v), want %s", tc.expr, min, ok, tc.minimals)
		}
	}
}

func TestProvableEmptyUsesSharedRangeParser(t *testing.T) {
	r := &mapReader{files: map[string]string{
		".node-version": "20.11.1\n",
		"package.json":  `{"engines":{"node":"^20.1.0"}}`,
	}}
	s := Resolve(context.Background(), r, []Entry{{Index: 0, Argv: []string{"node", "x.js"}, Dir: "."}})
	if len(s.Conflicts) != 0 {
		t.Fatalf("exact pin inside caret range must not conflict: %+v", s.Conflicts)
	}
	r = &mapReader{files: map[string]string{
		".node-version": "20.11.1\n",
		"package.json":  `{"engines":{"node":"^21.0.0"}}`,
	}}
	s = Resolve(context.Background(), r, []Entry{{Index: 0, Argv: []string{"node", "x.js"}, Dir: "."}})
	if len(s.Conflicts) != 1 || len(s.Conflicts[0].Facts) != 2 {
		t.Fatalf("exact pin outside caret range must conflict with both sources: %+v", s.Conflicts)
	}
}
