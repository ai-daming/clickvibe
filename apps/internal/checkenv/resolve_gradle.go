package checkenv

// Conservative static recognition for the literal project declaration
// shapes added for the Runner command entry (#1030): Java compatibility
// pins for bare java/javac and Gradle Wrapper entries, and a literal Exec
// task invoking Python that processResources depends on. The resolver
// never executes repository code or interprets arbitrary Gradle scripts;
// anything outside these literal forms stays an explicit unknown.

import (
	"errors"
	"path"
	"strings"
)

// javaEntry derives JDK facts for a bare java/javac entry from the nearest
// ancestor version file or literal build.gradle Java compatibility pins.
func (r *resolver) javaEntry(e Entry, dir string) {
	r.jdkDeclarations(e, dir)
}

// jdkDeclarations reads the nearest ancestor .java-version (when present)
// and Gradle build file (build.gradle or build.gradle.kts, whichever the
// nearest ancestor carries) adding every literal JDK version fact. It
// returns the build file's repository-relative path and content when that
// file was read completely.
func (r *resolver) jdkDeclarations(e Entry, dir string) (buildPath, src string, ok bool) {
	if v, st, file := r.nearestFile(e, dir, ".java-version"); st == readOK {
		if fv := firstField(v); fv != "" {
			r.addFact(e, file, Fact{Kind: FactHard, Tool: "jdk", Constraint: fv})
		}
	} else if st == readTruncated || st == readError {
		// The generic read failure was recorded without a tool; a
		// .java-version failure is a jdk declaration problem. The resolver
		// recorded the untyped one; discovery attributes it.
	}
	bsrc, st, bpath := r.nearestGradleBuild(e, dir)
	if st != readOK {
		return "", "", false
	}
	pins := gradleJavaDeclarations(bsrc)
	for _, v := range pins {
		r.addFact(e, bpath, Fact{Kind: FactHard, Tool: "jdk", Constraint: v})
	}
	// A Java version declaration whose value is a dynamic expression (a
	// variable, provider or function call) cannot be read statically: keep
	// it an explicit unparsed unknown naming the file instead of silently
	// defaulting the JDK. This holds even when a literal pin stands beside it
	// (an explicit dynamic constraint and a literal pin in one build file
	// cannot be told to agree statically, so picking the literal silently
	// would be a guess); the literal pin stays a hard fact.
	if gradleJavaDynamic(bsrc) {
		r.addUnknown(e, "jdk", UnknownUnparsed, bpath)
	}
	return bpath, bsrc, true
}

// gradleBuildNames are the Gradle build file names the resolver recognizes,
// in the order a directory carrying both is read (Groovy DSL first).
var gradleBuildNames = []string{"build.gradle", "build.gradle.kts"}

// nearestGradleBuild reads the nearest ancestor that carries a Gradle build
// file (build.gradle or build.gradle.kts). It returns the content, read
// status and path of the file actually used.
func (r *resolver) nearestGradleBuild(e Entry, dir string) (string, readStatus, string) {
	d := dir
	for i := 0; i <= maxAncestorDepth; i++ {
		for _, name := range gradleBuildNames {
			p := nearestPath(d, name)
			f, err := r.reader.Read(r.ctx, p)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			var st readStatus
			switch {
			case err == nil && f.Complete:
				return string(f.Data), readOK, p
			case err == nil:
				r.addUnknown(e, "jdk", UnknownTruncated, p)
				st = readTruncated
			default:
				r.addUnknown(e, "jdk", UnknownError, p)
				st = readError
			}
			return "", st, p
		}
		if d == "." || d == "/" || d == "" {
			break
		}
		d = path.Dir(d)
	}
	return "", readMissing, ""
}

// gradleEntry derives facts for a Gradle/Gradle Wrapper entry from the
// nearest build.gradle. Only the literal declaration forms documented in
// resolve.go are recognized: Java compatibility pins and an Exec task
// invoking python/python3 that processResources depends on. The Wrapper
// itself is never replaced or executed to discover these facts.
func (r *resolver) gradleEntry(e Entry, argv []string, dir string) {
	tool := programName(argv[0])
	buildPath, src, ok := r.jdkDeclarations(e, dir)
	if !ok {
		// No readable build.gradle declaration: keep the existing explicit
		// unknown so the Team can supplement it.
		r.addUnknown(e, tool, UnknownUnparsed, "")
		return
	}
	tasks := gradleExecPythonTasks(src)
	deps := gradleProcessResourceDeps(src)
	trigger, uncertain := gradleCommandTasks(argv[1:])
	if !trigger {
		if uncertain {
			r.addUnknown(e, tool, UnknownUnparsed, buildPath)
		}
		return
	}
	buildDir := path.Dir(buildPath)
	if buildDir == "." {
		buildDir = ""
	}
	for _, taskName := range deps {
		t, found := tasks[taskName]
		if !found {
			continue
		}
		wd, ok := resolveGradleWorkingDir(buildDir, t.workingDir)
		if !ok {
			r.addUnknown(e, tool, UnknownUnparsed, buildPath)
			continue
		}
		r.pythonEntry(e, "python3", wd)
	}
}

// gradleJavaDeclarations extracts literal Java version pins from Gradle
// build text (Groovy or Kotlin DSL): sourceCompatibility /
// targetCompatibility values, Gradle toolchain languageVersion pins and the
// jvmToolchain(N) shortcut. It recognizes the JavaVersion.toVersion("21"),
// JavaLanguageVersion.of(21) and JavaLanguageVersion.of("17") forms,
// jvmToolchain(21), JavaVersion.VERSION_21 constants and bare
// quoted/numeric literals; anything else (variables, providers, function
// calls) is ignored here and reported as an unparsed unknown by
// gradleJavaDynamic.
func gradleJavaDeclarations(src string) []string {
	var out []string
	for _, raw := range strings.Split(src, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		if i := strings.Index(line, "//"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		for _, rhs := range gradleJavaRHS(line) {
			if v, ok := parseGradleJavaVersion(rhs); ok {
				out = append(out, v)
			}
		}
		for _, arg := range gradleJvmToolchainArgs(line) {
			if v, ok := literalNumericVersion(arg); ok {
				out = append(out, v)
			}
		}
	}
	return out
}

// gradleJavaValueKeys are the declaration names a Gradle build file uses to
// pin a Java version.
var gradleJavaValueKeys = []string{"sourceCompatibility", "targetCompatibility", "languageVersion"}

// gradleJavaRHS returns the value text assigned to every Java version
// declaration on one line: `key = <value>` (Groovy DSL) or `key.set(<value>)`
// (Kotlin DSL). A bare mention of the key without an assignment yields
// nothing; an assignment whose `.set(` call is unclosed yields the empty
// string so the caller classifies it as a dynamic/unparsed value rather than
// ignoring it.
func gradleJavaRHS(line string) []string {
	var out []string
	for _, key := range gradleJavaValueKeys {
		for _, idx := range identifierIndexes(line, key) {
			rest := strings.TrimSpace(line[idx+len(key):])
			switch {
			case strings.HasPrefix(rest, "="):
				out = append(out, strings.TrimSpace(strings.TrimPrefix(rest, "=")))
			case strings.HasPrefix(rest, ".set("):
				rest = strings.TrimPrefix(rest, ".set(")
				if j := closingParen(rest); j >= 0 {
					out = append(out, strings.TrimSpace(rest[:j]))
				} else {
					out = append(out, "")
				}
			}
		}
	}
	return out
}

// closingParen returns the index of the `)` that closes an already-opened
// call argument list, balancing nested parentheses (so
// `JavaLanguageVersion.of(21)` inside `.set(...)` keeps its own paren).
// It returns -1 when the line never closes the call.
func closingParen(s string) int {
	depth := 0
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '(':
			depth++
		case ')':
			if depth == 0 {
				return i
			}
			depth--
		}
	}
	return -1
}

// identifierIndexes returns every occurrence of key in line at a
// non-identifier boundary.
func identifierIndexes(line, key string) []int {
	var out []int
	for off := 0; off < len(line); {
		i := identifierIndex(line[off:], key)
		if i < 0 {
			break
		}
		out = append(out, off+i)
		off += i + len(key)
	}
	return out
}

// gradleJvmToolchainArgs returns the argument text of every jvmToolchain(
// and jvmToolchain(...) shortcut call on one line (the text between the
// call's parentheses). A line may carry several calls.
func gradleJvmToolchainArgs(line string) []string {
	var out []string
	off := 0
	for {
		i := identifierIndex(line[off:], "jvmToolchain")
		if i < 0 {
			return out
		}
		i += off
		rest := line[i+len("jvmToolchain"):]
		rest = strings.TrimLeft(rest, " ")
		if !strings.HasPrefix(rest, "(") {
			off = i + len("jvmToolchain")
			continue
		}
		rest = rest[1:]
		if j := closingParen(rest); j >= 0 {
			out = append(out, strings.TrimSpace(rest[:j]))
			off = i + len("jvmToolchain") + 2 + j
		} else {
			out = append(out, "")
			break
		}
	}
	return out
}

// gradleJavaDynamic reports whether a Gradle build file contains a Java
// version declaration whose value is a dynamic expression no literal rule
// can interpret (a variable, provider or function call), including a
// jvmToolchain(<dynamic>) shortcut. It is reported as an explicit unparsed
// unknown so the version is never silently defaulted — even when a literal
// pin stands beside it.
func gradleJavaDynamic(src string) bool {
	for _, raw := range strings.Split(src, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		if i := strings.Index(line, "//"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		for _, rhs := range gradleJavaRHS(line) {
			if _, ok := parseGradleJavaVersion(rhs); !ok {
				return true
			}
		}
		for _, arg := range gradleJvmToolchainArgs(line) {
			if _, ok := literalNumericVersion(arg); !ok {
				return true
			}
		}
	}
	return false
}

// identifierIndex finds key in line at a non-identifier boundary.
func identifierIndex(line, key string) int {
	for off := 0; ; {
		i := strings.Index(line[off:], key)
		if i < 0 {
			return -1
		}
		i += off
		if i == 0 || !isIdentChar(line[i-1]) {
			end := i + len(key)
			if end == len(line) || !isIdentChar(line[end]) {
				return i
			}
		}
		off = i + len(key)
	}
}

func isIdentChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '$'
}

// parseGradleJavaVersion parses one literal Java compatibility value.
func parseGradleJavaVersion(rhs string) (string, bool) {
	rhs = strings.TrimSpace(strings.TrimRight(rhs, ";"))
	rhs = strings.TrimSpace(strings.TrimSuffix(rhs, "}"))
	if rest, ok := strings.CutPrefix(rhs, "JavaLanguageVersion.of("); ok {
		if j := strings.Index(rest, ")"); j >= 0 {
			rest = rest[:j]
		}
		inner := strings.TrimSpace(rest)
		return literalNumericVersion(inner)
	}
	if rest, ok := strings.CutPrefix(rhs, "JavaVersion.toVersion("); ok {
		// Stop at the call's own closing parenthesis so a single-line
		// declaration followed by another statement still parses.
		if j := strings.Index(rest, ")"); j >= 0 {
			rest = rest[:j]
		}
		inner := strings.TrimSpace(strings.TrimSuffix(rest, ")"))
		return literalNumericVersion(inner)
	}
	if rest, ok := strings.CutPrefix(rhs, "JavaVersion.VERSION_"); ok {
		v := strings.TrimSpace(rest)
		v = strings.TrimRight(v, ")")
		v = strings.ReplaceAll(v, "_", ".")
		if numericVersion(v) != nil {
			return v, true
		}
		return "", false
	}
	return literalNumericVersion(rhs)
}

func literalNumericVersion(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' && s[len(s)-1] == '"' || s[0] == '\'' && s[len(s)-1] == '\'') {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if s == "" || numericVersion(s) == nil {
		return "", false
	}
	return s, true
}

// gradleExecTask is one literal tasks.register('NAME', Exec) block with
// its workingDir expression and commandLine tokens.
type gradleExecTask struct {
	workingDir string
	command    []string
}

// gradleExecPythonTasks finds literal Exec task registrations whose
// commandLine invokes python or python3.
func gradleExecPythonTasks(src string) map[string]gradleExecTask {
	out := map[string]gradleExecTask{}
	lines := strings.Split(src, "\n")
	for i := 0; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(t, "tasks.register(") && !strings.HasPrefix(t, "tasks.register ") {
			continue
		}
		open := strings.Index(t, "{")
		if open < 0 {
			continue
		}
		header := t[:open]
		name, ok := firstQuoted(header)
		if !ok || !strings.Contains(header, "Exec") {
			continue
		}
		body, end := gradleBlockBody(lines, i, open)
		i = end
		var task gradleExecTask
		for _, raw := range body {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "//") {
				continue
			}
			if rest, ok := strings.CutPrefix(line, "workingDir"); ok {
				task.workingDir = strings.TrimSpace(rest)
				continue
			}
			if rest, ok := strings.CutPrefix(line, "commandLine"); ok {
				task.command = quotedTokens(rest)
			}
		}
		if len(task.command) < 2 {
			continue
		}
		prog := path.Base(task.command[0])
		if prog != "python" && prog != "python3" {
			continue
		}
		out[name] = task
	}
	return out
}

// gradleProcessResourceDeps lists task names a literal processResources
// block dependsOn (directly or via tasks.named('NAME')).
func gradleProcessResourceDeps(src string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	lines := strings.Split(src, "\n")
	for i := 0; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if strings.HasPrefix(t, "//") {
			continue
		}
		if strings.Contains(t, "processResources") && strings.Contains(t, "dependsOn") {
			addAllQuotedAfter(t, "dependsOn", add)
			continue
		}
		if !strings.Contains(t, "processResources") {
			continue
		}
		open := strings.Index(t, "{")
		if open < 0 {
			continue
		}
		header := t[:open]
		if !strings.Contains(header, "processResources") {
			continue
		}
		// Only block forms, not e.g. a dependency registration that merely
		// mentions processResources on a line without a block header.
		body, end := gradleBlockBody(lines, i, open)
		i = end
		for _, raw := range body {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "//") {
				continue
			}
			if !strings.Contains(line, "dependsOn") {
				continue
			}
			addAllQuotedAfter(line, "dependsOn", add)
		}
	}
	return out
}

func addAllQuotedAfter(line, marker string, add func(string)) {
	if i := strings.Index(line, marker); i >= 0 {
		line = line[i+len(marker):]
	}
	for _, tok := range quotedTokens(line) {
		add(tok)
	}
}

// gradleBlockBody returns the body lines inside the brace block opened at
// line index start/column open and the index of the closing line. Brace
// depth ignores braces inside simple quoted strings; the conservative
// shapes never contain nested braces outside task bodies.
func gradleBlockBody(lines []string, start, open int) ([]string, int) {
	depth := 0
	var body []string
	for i := start; i < len(lines); i++ {
		line := lines[i]
		if i == start {
			line = line[open:]
		}
		if i > start {
			body = append(body, lines[i])
		}
		depth += countBraces(line)
		if depth <= 0 {
			if i == start {
				// Block opened and closed on the same line: no body.
			}
			return body, i
		}
	}
	return body, len(lines) - 1
}

func countBraces(line string) int {
	depth := 0
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '{':
			depth++
		case '}':
			depth--
		}
	}
	return depth
}

func firstQuoted(s string) (string, bool) {
	toks := quotedTokens(s)
	if len(toks) == 0 {
		return "", false
	}
	return toks[0], true
}

// quotedTokens extracts single- or double-quoted string literals in order.
func quotedTokens(s string) []string {
	var out []string
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\'' && c != '"' {
			continue
		}
		quote := c
		j := i + 1
		for ; j < len(s); j++ {
			if s[j] == quote {
				break
			}
		}
		if j >= len(s) {
			break
		}
		out = append(out, s[i+1:j])
		i = j
	}
	return out
}

// gradleCommandTasks classifies the task names on a Gradle/Gradle Wrapper
// argv. trigger reports whether a task whose Gradle graph reaches
// processResources is selected (the lifecycle tasks where that is certain
// for the Java/application plugins); uncertain reports a task token that
// is not one of those known lifecycle names. Options such as --version and
// --help name no task and are neither trigger nor uncertain.
func gradleCommandTasks(args []string) (trigger, uncertain bool) {
	lifecycle := map[string]bool{
		"processResources": true,
		"classes":          true,
		"testClasses":      true,
		"test":             true,
		"check":            true,
		"build":            true,
		"assemble":         true,
		"jar":              true,
		"bootJar":          true,
		"run":              true,
	}
	valueFlags := map[string]bool{
		"-p": true, "--project-dir": true, "-b": true, "--build-file": true,
		"-c": true, "--settings-file": true, "--tests": true, "--exclude-task": true,
	}
	skipNext := false
	for _, a := range args {
		if skipNext {
			skipNext = false
			continue
		}
		if strings.HasPrefix(a, "-") {
			if valueFlags[a] {
				skipNext = true
			}
			continue
		}
		name := a
		if i := strings.LastIndex(name, ":"); i >= 0 {
			name = name[i+1:]
		}
		if lifecycle[name] {
			trigger = true
		} else {
			uncertain = true
		}
	}
	return trigger, uncertain
}

// resolveGradleWorkingDir resolves the two literal workingDir expressions
// used by the project declaration: rootDir followed by zero or more
// .parentFile hops, or a quoted relative literal. buildDir is the
// repository-relative directory containing build.gradle ("" for the
// repository root).
func resolveGradleWorkingDir(buildDir, expr string) (string, bool) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		// Gradle's default workingDir is the project directory.
		if buildDir == "" {
			return ".", true
		}
		return buildDir, true
	}
	if strings.HasPrefix(expr, "rootDir") {
		rest := expr[len("rootDir"):]
		rel := buildDir
		for rest != "" {
			rest = strings.TrimSpace(rest)
			if !strings.HasPrefix(rest, ".parentFile") {
				return "", false
			}
			rest = rest[len(".parentFile"):]
			if rel == "" || rel == "." {
				rel = "."
				continue
			}
			rel = path.Dir(rel)
			if rel == "." {
				rel = ""
			}
		}
		if rel == "" {
			return ".", true
		}
		return rel, true
	}
	if len(expr) >= 2 && (expr[0] == '\'' || expr[0] == '"') {
		lit := strings.Trim(expr, `"'`)
		if safeRelativeLiteralPath(lit) {
			return path.Join(buildDir, lit), true
		}
	}
	return "", false
}
