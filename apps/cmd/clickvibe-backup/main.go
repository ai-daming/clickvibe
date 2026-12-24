// clickvibe-backup backs a ClickVibe Server installation up to, and
// restores it from, an operator-chosen filesystem destination. It runs
// offline: it never contacts a Server process and only reads the
// quiesced data directory and project repositories named by a
// server.json configuration.
//
// Usage:
//
//	clickvibe-backup backup -config server.json -dest DIR [-allow-active]
//	clickvibe-backup status  -dest DIR [-config server.json] [-size-only] [-json]
//	clickvibe-backup verify  -dest DIR
//	clickvibe-backup restore -dest DIR [-manifest ID|latest] -into DIR [-overwrite]
//	clickvibe-backup mark    -dest DIR [-manifest ID|latest] -data-dir DIR -proof-into DIR
//
// See apps/README.md for the operating procedure.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/backup"
	"github.com/ai-daming/clickvibe/apps/internal/buildinfo"
	"github.com/ai-daming/clickvibe/apps/internal/obs"
)

func main() {
	if buildinfo.PrintVersion(os.Args[1:], os.Stdout) {
		return
	}
	obs.Install("backup")
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "clickvibe-backup:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, "usage: clickvibe-backup backup|status|verify|restore|mark [flags]\n(run with -h on a subcommand for its flags)\n")
}

// fallbackList collects repeated -fallback flags in argument order.
type fallbackList []string

func (l *fallbackList) String() string { return strings.Join(*l, ", ") }

func (l *fallbackList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

func run(cmd string, args []string) error {
	switch cmd {
	case "backup":
		return cmdBackup(args)
	case "status":
		return cmdStatus(args)
	case "verify":
		return cmdVerify(args)
	case "restore":
		return cmdRestore(args)
	case "mark":
		return cmdMark(args)
	case "-h", "-help", "--help":
		usage()
		return nil
	default:
		usage()
		return fmt.Errorf("unknown command %q", cmd)
	}
}

func cmdBackup(args []string) error {
	fs := flag.NewFlagSet("backup", flag.ExitOnError)
	config := fs.String("config", "server.json", "server configuration (data_dir and projects)")
	dest := fs.String("dest", "", "backup destination directory")
	allowActive := fs.Bool("allow-active", false, "override the active-lease refusal (risks a torn snapshot)")
	var fallbacks fallbackList
	fs.Var(&fallbacks, "fallback", "independent backup or tier destination consulted when the primary destination cannot serve a released segment (content-addressed object or mirrored original layout; repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dest == "" {
		return errors.New("-dest is required")
	}
	m, err := backup.Run(*dest, *config, backup.RunOptions{AllowActive: *allowActive, FallbackDests: fallbacks})
	if err != nil {
		return err
	}
	fmt.Printf("backup %s complete: %d files, %d bytes covered, %d new objects (%d new bytes)",
		m.ID, m.Stats.Files, m.Stats.Bytes, m.Stats.NewObjects, m.Stats.NewBytes)
	if m.Stats.CatalogFiles > 0 {
		fmt.Printf(", %d released segment(s) covered from verified catalog copies (%d bytes)", m.Stats.CatalogFiles, m.Stats.CatalogBytes)
	}
	if m.Stats.DroppedFiles > 0 {
		fmt.Printf(", %d file(s) dropped as legitimately retired by the source lifecycle", m.Stats.DroppedFiles)
	}
	fmt.Println()
	return nil
}

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	dest := fs.String("dest", "", "backup destination directory")
	config := fs.String("config", "", "server configuration; when set, also reports un-backed-up changes")
	sizeOnly := fs.Bool("size-only", false, "classify pending changes by size only (fast, approximate)")
	asJSON := fs.Bool("json", false, "print machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dest == "" {
		return errors.New("-dest is required")
	}
	st, err := backup.Status(*dest)
	if err != nil {
		return err
	}
	var pending []backup.PendingChange
	if *config != "" {
		pending, _, err = backup.Pending(*dest, *config, *sizeOnly)
		if err != nil {
			return err
		}
	}
	if *asJSON {
		out := struct {
			*backup.DestinationStatus
			Pending []backup.PendingChange `json:"pending,omitempty"`
		}{st, pending}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	if st.LastID == "" {
		fmt.Println("no successful backup yet in", *dest)
	} else {
		fmt.Printf("last success: %s (%s)\n", backup.FormatCreated(st.LastCreated), st.LastID)
		fmt.Printf("distinct objects in destination: %d (%d bytes)\n", st.Objects, st.Bytes)
		for _, mi := range st.Manifests {
			fmt.Printf("  %s  files=%d bytes=%d new=%d(%dB) data=%s projects=%v\n",
				backup.FormatCreated(mi.Created), mi.Stats.Files, mi.Stats.Bytes,
				mi.Stats.NewObjects, mi.Stats.NewBytes, mi.Coverage.DataDir, mi.Coverage.Projects)
		}
	}
	for _, p := range st.Problems {
		fmt.Printf("problem: %s\n", p)
	}
	if *config != "" {
		if len(pending) == 0 {
			fmt.Println("pending: none; source is fully covered")
		} else {
			fmt.Printf("pending: %d entr(y/ies) not covered by the latest manifest\n", len(pending))
			for _, c := range pending {
				fmt.Printf("  %s %s (%d bytes)\n", c.Reason, c.Path, c.Bytes)
			}
			fmt.Println("daily increment: run `clickvibe-backup backup` as above; periodically prove an old manifest with `mark` and sample-restore it before trusting the chain.")
		}
	}
	return nil
}

func cmdVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	dest := fs.String("dest", "", "backup destination directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dest == "" {
		return errors.New("-dest is required")
	}
	bad, err := (backup.Store{Root: *dest}).Verify()
	if err != nil {
		return err
	}
	if len(bad) > 0 {
		return fmt.Errorf("%d object(s) corrupt: %v", len(bad), bad)
	}
	fmt.Println("all objects verify")
	return nil
}

func cmdRestore(args []string) error {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	dest := fs.String("dest", "", "backup destination directory")
	manifest := fs.String("manifest", "latest", "manifest id, file name or path (latest by default)")
	into := fs.String("into", "", "isolated empty target directory")
	overwrite := fs.Bool("overwrite", false, "allow restoring into an existing non-empty directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dest == "" || *into == "" {
		return errors.New("-dest and -into are required")
	}
	m, err := backup.Restore(*dest, *manifest, *into, backup.RestoreOptions{Overwrite: *overwrite})
	if err != nil {
		return err
	}
	fmt.Printf("restored %s (%d files) into %s\n", m.ID, len(m.Entries), *into)
	fmt.Println("next steps: point a fresh server.json data_dir at <target>/data, project paths at <target>/project/<name>; indexes rebuild on normal Server startup; verify each Git repository with git fsck before first use.")
	return nil
}

func cmdMark(args []string) error {
	fs := flag.NewFlagSet("mark", flag.ExitOnError)
	dest := fs.String("dest", "", "backup destination directory")
	manifest := fs.String("manifest", "latest", "manifest id, file name or path (latest by default)")
	dataDir := fs.String("data-dir", "", "server data directory to record the proof marker in")
	proofInto := fs.String("proof-into", "", "isolated empty directory for the proof restore (removed content stays yours to keep or delete)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dest == "" || *dataDir == "" || *proofInto == "" {
		return errors.New("-dest, -data-dir and -proof-into are required")
	}
	p, err := backup.MarkVerified(*dest, *manifest, *dataDir, *proofInto, time.Now())
	if err != nil {
		return err
	}
	fmt.Printf("marked manifest %s verified at %s (%s)\n", p.Manifest, p.VerifiedAt, filepath.Join(*dataDir, filepath.FromSlash(backup.ProofMarkerName)))
	return nil
}
