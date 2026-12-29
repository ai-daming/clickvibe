package protocol

import (
	"errors"
	"strings"
)

// NormalizeOptions keeps only the real answer choices supplied with a
// question: surrounding whitespace is removed and blank entries are dropped.
// With no real choice the result is nil and the question stays free-form.
// This is the single shared normalization for cv_needs_input's options; the
// Team tool, the Server guards and the channel renderers must all agree on
// it, so an option clicked on any channel matches the stored text verbatim.
func NormalizeOptions(raw []string) []string {
	var out []string
	for _, opt := range raw {
		if opt = strings.TrimSpace(opt); opt != "" {
			out = append(out, opt)
		}
	}
	return out
}

// ErrRecommendationInvalid marks a recommended_option that names no member
// of the question's normalized options. Callers reject the write; a legacy
// comment without the field never reaches this error.
var ErrRecommendationInvalid = errors.New("recommended option is not one of the question's options")

// NormalizeRecommendedOption validates a question's recommended option
// against its normalized options. Empty (the historical, field-absent shape)
// stays empty and is always valid — old questions and pure free-form
// questions keep their behavior. A non-empty value must, after trimming,
// equal exactly one member of options; anything else returns
// ErrRecommendationInvalid, including a recommendation on a question with
// no options at all. The returned value is the trimmed text, suitable for
// storing verbatim and for binding a clicked option reply.
func NormalizeRecommendedOption(options []string, raw string) (string, error) {
	rec := strings.TrimSpace(raw)
	if rec == "" {
		return "", nil
	}
	for _, opt := range options {
		if opt == rec {
			return rec, nil
		}
	}
	return "", ErrRecommendationInvalid
}
