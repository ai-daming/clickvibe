package runlog

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// MergeCheckDiagnosticLimit is the maximum size of a sanitized check tail.
const MergeCheckDiagnosticLimit = 16 << 10

func mergeCheckDir(taskID string) string {
	sum := sha256.Sum256([]byte(taskID))
	return "merge-check-" + hex.EncodeToString(sum[:])
}

func openMergeCheckRoot(root string, create bool) (*os.Root, error) {
	if root == "" {
		return nil, errors.New("missing log root")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if create {
		if err := os.MkdirAll(abs, 0700); err != nil {
			return nil, err
		}
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return nil, err
	}
	return openLogDir(info, func() (*os.Root, error) { return os.OpenRoot(abs) })
}

func openLogDir(info os.FileInfo, open func() (*os.Root, error)) (*os.Root, error) {
	if !info.IsDir() {
		return nil, errors.New("expected a log directory")
	}
	dir, err := open()
	if err != nil {
		return nil, err
	}
	actual, err := dir.Stat(".")
	if err == nil && os.SameFile(info, actual) {
		return dir, nil
	}
	dir.Close()
	return nil, errors.New("log directory changed while opening")
}

func openMergeCheckDir(scope *os.Root, name string) (*os.Root, error) {
	info, err := scope.Lstat(name)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("expected a private merge check directory")
	}
	return openLogDir(info, func() (*os.Root, error) { return scope.OpenRoot(name) })
}

func mergeCheckName(id string) (string, bool) {
	_, err := hex.DecodeString(id)
	return id + ".log", len(id) == 32 && err == nil
}

// WriteMergeCheckDiagnostic writes an already sanitized tail. A fresh ID
// makes it safe to write before the row commits. Only the committed index
// makes the file visible to the repair route.
func WriteMergeCheckDiagnostic(root, taskID, tail string) (string, error) {
	if taskID == "" || len(tail) == 0 || len(tail) > MergeCheckDiagnosticLimit {
		return "", errors.New("invalid merge check diagnostic")
	}
	scope, err := openMergeCheckRoot(root, true)
	if err != nil {
		return "", err
	}
	defer scope.Close()
	taskDir := mergeCheckDir(taskID)
	if err := scope.Mkdir(taskDir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	dir, err := openMergeCheckDir(scope, taskDir)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(random[:])
	name, _ := mergeCheckName(id)
	temp := id + ".tmp"
	file, err := dir.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	n, err := io.WriteString(file, tail)
	if err == nil && n != len(tail) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return "", errors.Join(err, dir.Remove(temp))
	}
	// Install the completed file atomically. Link refuses an existing
	// destination, including a symlink.
	if err := dir.Link(temp, name); err != nil {
		return "", errors.Join(err, dir.Remove(temp))
	}
	if err := dir.Remove(temp); err != nil {
		return "", errors.Join(err, dir.Remove(name))
	}
	return id, nil
}

// MergeCheckDiagnosticPath resolves a committed task-local index only if the
// private file can be opened and has a valid size.
func MergeCheckDiagnosticPath(root, taskID, id string) string {
	name, ok := mergeCheckName(id)
	if !ok || taskID == "" {
		return ""
	}
	scope, err := openMergeCheckRoot(root, false)
	if err != nil {
		return ""
	}
	defer scope.Close()
	taskDir := mergeCheckDir(taskID)
	dir, err := openMergeCheckDir(scope, taskDir)
	if err != nil {
		return ""
	}
	defer dir.Close()
	info, err := dir.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 ||
		info.Size() <= 0 || info.Size() > MergeCheckDiagnosticLimit {
		return ""
	}
	file, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return ""
	}
	defer file.Close()
	actual, err := file.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return ""
	}
	return filepath.Join(scope.Name(), taskDir, name)
}

// RemoveMergeCheckDiagnostics is idempotent and removes only the task's
// diagnostic directory. Root.RemoveAll never follows a symlink entry.
func RemoveMergeCheckDiagnostics(root, taskID string) error {
	if root == "" || taskID == "" {
		return nil
	}
	scope, err := openMergeCheckRoot(root, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer scope.Close()
	return scope.RemoveAll(mergeCheckDir(taskID))
}

// DiscardMergeCheckDiagnostic removes a file whose index did not commit.
func DiscardMergeCheckDiagnostic(root, taskID, id string) error {
	name, ok := mergeCheckName(id)
	if !ok || taskID == "" {
		return errors.New("invalid merge check diagnostic index")
	}
	scope, err := openMergeCheckRoot(root, false)
	if err != nil {
		return err
	}
	defer scope.Close()
	dir, err := openMergeCheckDir(scope, mergeCheckDir(taskID))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Remove(name)
}
