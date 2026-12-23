package tempwrite

import (
	"os"
	"testing"
)

func TestSameUserAtRecognizesOwnDirectory(t *testing.T) {
	dir := t.TempDir()
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if !SameUserAt(dir, info) {
		t.Fatal("SameUserAt must recognize the current user's own directory")
	}
}
