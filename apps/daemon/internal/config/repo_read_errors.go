package config

import "errors"

// Repository config resolution distinguishes saved data failures from storage
// failures so the control API can report a safe cause without leaking details.
var (
	ErrInvalidSavedRepoOverride = errors.New("saved repository override is invalid")
	ErrRepoConfigStorage        = errors.New("repository configuration storage is unavailable")
)
