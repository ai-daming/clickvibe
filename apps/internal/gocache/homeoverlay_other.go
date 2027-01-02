//go:build !linux

package gocache

import "os"

func isHomeOverlayMetadata(*os.File) (bool, error) {
	return false, nil
}
