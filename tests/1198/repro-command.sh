# Repro of TestLiveAuthorizedUsrLocalToolPath failure mechanism (Linux, live bwrap)
# 1) Baseline: cd apps && go test ./internal/fsbox/ -run TestLiveAuthorizedUsrLocalToolPath -v
#    -> FAIL: /usr/local lists "bin lib"; /usr/local/bin lists fsbox-live-tool + mihomo
# 2) Dump the exact argv: zz_dump_argv_test.go in apps/internal/fsbox prints Argv() output
#    (Spec{Dir: work, SystemRuntime: true, Aliases: [{Host: tooldir, Box: "/usr/local/bin/fsbox-live-tool"}]})
# 3) Run that argv verbatim (paths repointed to $TMPDIR):
#    -> /usr/local lists "bin lib"; /usr/local/lib/node_modules lists @musistudio, reasonix
#       cat /usr/local/lib/node_modules/reasonix/package.json -> ENOENT (phantom dirs are empty tmpfs, no host content)
#    -> /usr/local/bin lists fsbox-live-tool + mihomo
