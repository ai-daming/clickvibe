package checkenv

import (
	"context"
	"strings"
	"testing"
)

// Minimal literal excerpt of the MamaMate apps/server/build.gradle shape
// from the design snapshot (aa4ea37): Java compatibility pins, a Python
// Exec task with a rootDir working directory, and processResources
// depending on it.
const mamaMateBuildGradle = `plugins {
    id 'java'
}

tasks.register('preparePosterFonts', Exec) {
    workingDir rootDir.parentFile.parentFile
    commandLine 'python3', 'scripts/prepare-poster-fonts.py'
}

processResources {
    dependsOn tasks.named('preparePosterFonts')
}

java {
    sourceCompatibility = JavaVersion.toVersion("21")
    targetCompatibility = JavaVersion.toVersion("21")
}
`

func TestResolveGradleWrapperDeclarations(t *testing.T) {
	files := map[string]string{
		"apps/server/build.gradle":         mamaMateBuildGradle,
		"scripts/prepare-poster-fonts.py":  "print('fonts')\n",
		".python-version":                  "3.12.4\n",
		".node-version":                    "26.13.0\n",
		"package.json":                     `{"packageManager":"pnpm@10.34.10"}`,
		"pnpm-lock.yaml":                   "lockfileVersion: 9\n",
		"apps/server/gradle/wrapper/x.txt": "wrapper\n",
	}
	r := &mapReader{files: files}

	// Wrapper through sh -c cd apps/server: test reaches processResources,
	// so JDK 21 and Python 3.12.4 (from the script's effective working
	// directory, the repo root) are hard facts.
	s := Resolve(context.Background(), r, []Entry{
		{Index: 0, Argv: []string{"sh", "-c", "cd apps/server && ./gradlew test"}, Dir: "."},
	})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "jdk", Constraint: "21",
		Origin: Origin{File: "apps/server/build.gradle", Entry: 0}})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "python", Constraint: "3.12.4",
		Origin: Origin{File: ".python-version", Entry: 0}})
	// The root pnpm declaration belongs to another entry family and must
	// not become a fact of this gradle entry.
	noFactTool(t, s, "pnpm")

	// --version is an explicit entry that does not run processResources:
	// JDK is still declared, Python is not pulled in.
	s = Resolve(context.Background(), r, []Entry{
		{Index: 0, Argv: []string{"./gradlew", "--version"}, Dir: "apps/server"},
	})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "jdk", Constraint: "21",
		Origin: Origin{File: "apps/server/build.gradle", Entry: 0}})
	noFactTool(t, s, "python")

	// Without .python-version the Python requirement falls back to the
	// compatible python3/3 line.
	delete(files, ".python-version")
	s = Resolve(context.Background(), r, []Entry{
		{Index: 0, Argv: []string{"./gradlew", "test"}, Dir: "apps/server"},
	})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "python", Constraint: "python3",
		Origin: Origin{Entry: 0}})
}

func TestResolveJavaJavacAndGradleConflicts(t *testing.T) {
	// Bare javac in the project directory reads the same literal build
	// declaration.
	files := map[string]string{
		"apps/server/build.gradle": mamaMateBuildGradle,
	}
	s := Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"javac", "Main.java"}, Dir: "apps/server"},
	})
	wantFact(t, s, Fact{Kind: FactHard, Tool: "jdk", Constraint: "21",
		Origin: Origin{File: "apps/server/build.gradle", Entry: 0}})

	// .java-version and build.gradle disagree: conflict names both files.
	files[".java-version"] = "17\n"
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"java", "Main.java"}, Dir: "apps/server"},
	})
	if len(s.Conflicts) != 1 {
		t.Fatalf("expected jdk conflict, got %+v", s.Conflicts)
	}
	note := s.Conflicts[0].Note
	if !strings.Contains(note, ".java-version") || !strings.Contains(note, "apps/server/build.gradle") {
		t.Fatalf("conflict must name both sources, got %q", note)
	}

	// sourceCompatibility and targetCompatibility disagree: conflict.
	delete(files, ".java-version")
	files["apps/server/build.gradle"] = strings.Replace(strings.Replace(mamaMateBuildGradle,
		`targetCompatibility = JavaVersion.toVersion("21")`, `targetCompatibility = JavaVersion.toVersion("17")`, 1),
		`sourceCompatibility = JavaVersion.toVersion("21")`, `sourceCompatibility = JavaVersion.toVersion("21")`, 1)
	s = Resolve(context.Background(), &mapReader{files: files}, []Entry{
		{Index: 0, Argv: []string{"./gradlew", "test"}, Dir: "apps/server"},
	})
	if len(s.Conflicts) != 1 {
		t.Fatalf("expected source/target jdk conflict, got %+v", s.Conflicts)
	}
}

func TestParseSimpleCommandConservative(t *testing.T) {
	cases := []struct {
		cmd     string
		dir     string
		tokens  []string
		workdir string
		ok      bool
	}{
		{"npm ci --no-fund --no-audit", ".", []string{"npm", "ci", "--no-fund", "--no-audit"}, ".", true},
		{"cd apps/web && npm ci", ".", []string{"npm", "ci"}, "apps/web", true},
		{"cd apps/server && ./gradlew test --tests Foo", ".", []string{"./gradlew", "test", "--tests", "Foo"}, "apps/server", true},
		{"python3 script.py", ".", []string{"python3", "script.py"}, ".", true},
		{"npm ci | cat", ".", nil, "", false},
		{"npm ci && npm test", ".", nil, "", false},
		{"cd $DIR && npm ci", ".", nil, "", false},
		{"cd $(pwd) && npm ci", ".", nil, "", false},
		{"cd apps/web; npm ci", ".", nil, "", false},
		{"cd ../outside && npm ci", ".", nil, "", false},
		{"cd /tmp && npm ci", ".", nil, "", false},
		{"npm ci > out.txt", ".", nil, "", false},
		{`npm ci "quoted"`, ".", nil, "", false},
		{"", ".", nil, "", false},
		// F2: a newline is a shell command separator and must be rejected
		// even though whitespace collapsing would merge the two commands.
		{"npm --version\nrm -rf out", ".", nil, "", false},
		{"cd apps/web && npm --version\nnpm ci", ".", nil, "", false},
		{"cd apps/web\nnpm ci", ".", nil, "", false},
		// "cd -" jumps to $OLDPWD: the effective directory is not the
		// literal in the command.
		{"cd - && npm ci", ".", nil, "", false},
		{"cd -", ".", nil, "", false},
	}
	for _, tc := range cases {
		tokens, workdir, ok := ParseSimpleCommand(tc.cmd, tc.dir)
		if ok != tc.ok {
			t.Fatalf("ParseSimpleCommand(%q) ok=%v, want %v (tokens=%v workdir=%q)", tc.cmd, ok, tc.ok, tokens, workdir)
		}
		if !ok {
			continue
		}
		if workdir != tc.workdir || strings.Join(tokens, " ") != strings.Join(tc.tokens, " ") {
			t.Fatalf("ParseSimpleCommand(%q) = %v in %q, want %v in %q", tc.cmd, tokens, workdir, tc.tokens, tc.workdir)
		}
	}
}
