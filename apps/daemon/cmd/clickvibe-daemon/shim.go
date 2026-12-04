package main

import (
	"errors"
	"flag"
	"os"
	"syscall"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
)

func runShim(args []string) error {
	flags := flag.NewFlagSet("clickvibe-daemon shim", flag.ContinueOnError)
	dir := flags.String("dir", "", "shim state directory")
	reportStartup := flags.Bool("report-startup", false, "report startup failures to the launcher")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *dir == "" || flags.NArg() != 0 {
		return errors.New("shim requires exactly --dir <directory>")
	}
	// The launcher sends the child environment over an inherited pipe.
	const bootstrapFD = 3
	syscall.CloseOnExec(bootstrapFD)
	bootstrap := os.NewFile(bootstrapFD, "shim-bootstrap")
	if bootstrap == nil {
		return errors.New("shim bootstrap pipe is unavailable")
	}
	defer bootstrap.Close()
	if !*reportStartup {
		return shim.Serve(*dir, bootstrap)
	}
	const reporterFD = 4
	syscall.CloseOnExec(reporterFD)
	reporter := os.NewFile(reporterFD, "shim-startup")
	if reporter == nil {
		return errors.New("shim startup reporter is unavailable")
	}
	defer reporter.Close()
	return shim.ServeWithReporter(*dir, bootstrap, reporter)
}
