package team

import (
	"io"
	"strings"

	"github.com/klauspost/compress/zstd"
)

type nativeZstdReader struct{ *zstd.Decoder }

func (r *nativeZstdReader) Close() error {
	r.Decoder.Close()
	return nil
}

func newNativeZstdReader(r io.Reader) (io.ReadCloser, error) {
	z, err := zstd.NewReader(r)
	if err != nil {
		return nil, err
	}
	return &nativeZstdReader{Decoder: z}, nil
}

// scrubNativeErr keeps a bounded diagnostic while removing private state
// paths so gaps never disclose the absolute private CLI directory.
func scrubNativeErr(err error, paths ...string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	for _, p := range paths {
		if p == "" {
			continue
		}
		msg = strings.ReplaceAll(msg, p, "[private-cli-state]")
	}
	return boundedNativeErr(errString(msg))
}

type errString string

func (e errString) Error() string { return string(e) }
