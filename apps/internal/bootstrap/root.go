// Root recognition for a no-argument entry. The default root is the current
// working directory, which keeps the existing manual layout (<root>/bin,
// configs beside it) working. A plainly isolated, just-extracted directory
// (the entry plus the other prebuilt programs, no configuration or earlier
// choice record) is detected so the entry can tell the customer what it sees
// and let them confirm or name the install path; nothing is written here.
package bootstrap

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// EntryName is the init program's file name on this host.
func EntryName() string { return exeName("clickvibe-init") }

// exeName appends the platform executable suffix used by the manual layout.
func exeName(base string) string {
	if entrySuffix != "" {
		return base + entrySuffix
	}
	return base
}

// programNames are the prebuilt programs a matching-system artifact set
// carries. Intake is optional, so it is listed but not required to recognize
// the set.
var programNames = []string{"clickvibe-server", "clickvibe-runner", "clickvibe-intake"}

// RecognizedLayout describes what the default root already looks like.
type RecognizedLayout struct {
	Root       string   `json:"root"`
	BinDir     string   `json:"bin_dir"`
	HasEntry   bool     `json:"has_entry"`
	Programs   []string `json:"programs,omitempty"`
	ChoiceFile bool     `json:"has_choice_record"`
	ConfigFile bool     `json:"has_config"`

	// entryDir is the directory the entry program was found in (root or
	// bin). Isolated is only true when the prebuilt programs sit directly
	// beside the entry, as in a just-extracted download; the manual
	// <root>/bin install layout is never mistaken for the download folder.
	entryDir string
}

// Isolated reports whether the directory is plainly the downloaded artifact
// directory itself: the entry program sits directly beside the other prebuilt
// programs (both in the directory itself, not in its bin/ subdirectory) and
// there is no earlier configuration or choice record. Acting as the install
// root would put the bin/ layout inside the download folder, so the entry asks
// the customer to confirm or name a different path. Programs already placed
// in <root>/bin follow the manual install layout and are never an isolated
// download folder, even before any choice record exists.
func (l RecognizedLayout) Isolated() bool {
	if !l.HasEntry || len(l.Programs) == 0 || l.ChoiceFile || l.ConfigFile || l.entryDir != l.Root {
		return false
	}
	for _, p := range l.Programs {
		if filepath.Dir(p) == l.Root {
			return true
		}
	}
	return false
}

// Known reports whether the directory already looks like an install root: an
// earlier choice record, service configuration, or the other programs placed
// beside the entry or under bin/. A lone entry in an arbitrary folder is not
// "known": that is simply where the entry was run from.
func (l RecognizedLayout) Known() bool {
	return len(l.Programs) > 0 || l.ChoiceFile || l.ConfigFile
}

// Recognize inspects only the resolved root's own entry and bin/ directory
// (no recursion into private directories) and reports what is already there.
func Recognize(root string) RecognizedLayout {
	r, bin := ResolvePaths(root)
	l := RecognizedLayout{Root: r, BinDir: bin}
	for _, dir := range []string{r, bin} {
		if _, err := os.Stat(filepath.Join(dir, EntryName())); err == nil {
			l.HasEntry = true
			l.entryDir = dir
			break
		}
	}
	for _, name := range programNames {
		for _, dir := range []string{r, bin} {
			if _, err := os.Stat(filepath.Join(dir, exeName(name))); err == nil {
				l.Programs = append(l.Programs, filepath.Join(dir, exeName(name)))
				break
			}
		}
	}
	if _, err := os.Stat(StatePath(r)); err == nil {
		l.ChoiceFile = true
	}
	for _, cfg := range []string{"server.json", "runner.json", "intake.json"} {
		if _, err := os.Stat(filepath.Join(r, cfg)); err == nil {
			l.ConfigFile = true
			break
		}
	}
	return l
}

// ParseInstallDir validates a customer-typed install directory. A blank
// answer keeps the default root; otherwise the answer must be an existing
// directory or creatable under an existing directory. Relative answers stay
// relative to the current working directory.
func ParseInstallDir(answer, cwd string) (string, error) {
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return filepath.Clean(cwd), nil
	}
	if strings.ContainsAny(answer, "\x00\r\n") {
		return "", errors.New("bootstrap: install path contains control characters")
	}
	if !filepath.IsAbs(answer) {
		answer = filepath.Join(cwd, answer)
	}
	answer = filepath.Clean(answer)
	info, err := os.Stat(answer)
	if err == nil && !info.IsDir() {
		return "", &notDirError{path: answer}
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err != nil {
		// Missing: the parent must exist so the choice is a typo check, not
		// a lookup through unrelated directories.
		if _, perr := os.Stat(filepath.Dir(answer)); perr != nil {
			return "", &missingParentError{path: answer}
		}
	}
	return answer, nil
}

type notDirError struct{ path string }

func (e *notDirError) Error() string { return "install path " + e.path + " is not a directory" }

type missingParentError struct{ path string }

func (e *missingParentError) Error() string {
	return "install path " + e.path + " does not exist and neither does its parent directory"
}
