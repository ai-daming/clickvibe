package procenv

// jvmHomeEnv pins the JVM system property user.home to the managed home.
// The HotSpot JVM fills user.home from the account database (getpwuid on
// Unix, the Windows profile), never from the HOME environment variable —
// verified locally on JDK 21.0.1, 21.0.13 and 25.0.2 with an isolated
// HOME — so home isolation through HOME/XDG alone cannot reach JVM tools.
// JAVA_TOOL_OPTIONS reaches every JVM launcher (java, javac, mvn, gradle
// and their daemons) and is applied before the command line, so an
// explicit -Duser.home from a tool's own deployment configuration still
// wins. Ambient JAVA_TOOL_OPTIONS and _JAVA_OPTIONS never enter a managed
// composition (the BaseEnv allowlist), so the managed value is never
// overridden or extended by the host. The pin covers what tool-specific
// cache redirects leave open: Maven's default settings.xml lookup under
// user.home/.m2 on Maven 3.8 and earlier and its default local repository
// under user.home/.m2/repository, the JVM preferences and .java
// directories, and any plain java tool.
//
// The path is wrapped in double quotes around the property value. The JVM
// launcher splits JAVA_TOOL_OPTIONS on whitespace and treats a quoted run
// as one token, so a space-bearing managed home would otherwise be split
// into two options — the JVM then refuses to start ("Unrecognized option")
// or, worse, reads the wrong home. Quoting only the value is the form the
// JVM launcher accepts: quoting the whole option leaves the quotes inside
// the property value. Backslashes are preserved literally inside the
// quotes, so a Windows absolute path keeps its separators. Both verified
// against the local JDKs with a space-bearing home.
func jvmHomeEnv(home string) string {
	return `JAVA_TOOL_OPTIONS=-Duser.home="` + home + `"`
}

// jvmEnv composes the single JAVA_TOOL_OPTIONS entry a managed process
// carries: the user.home pin above and — on darwin — the managed runtime
// temp pin (jvmTempOption, #1217) pointed at the same task-private tmp the
// TMPDIR entry names. One entry, because a duplicated environment name
// would leave the launcher-observed value ambiguous; the JVM launcher
// applies space-separated options in one value in order, so the composed
// value reads as two options.
func jvmEnv(home, tmp string) string {
	options := jvmHomeEnv(home)
	if temp := jvmTempOption(tmp); temp != "" {
		options += " " + temp
	}
	return options
}
