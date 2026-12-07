// Package webauth provides credential validation and hashing for the daemon.
package webauth

import (
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

const (
	// MaxUsernameLen is the maximum accepted username length in bytes.
	MaxUsernameLen = 64
	// MinPasswordLen is the minimum accepted password length in bytes.
	MinPasswordLen = 12
	// MaxPasswordLen is bcrypt's 72-byte password limit.
	MaxPasswordLen = 72
)

var (
	errUsernameEmpty  = errors.New("webauth: username must not be empty")
	errUsernameLength = fmt.Errorf("webauth: username must be 1 to %d ASCII bytes", MaxUsernameLen)
	errUsernameChars  = errors.New("webauth: username must start with a letter or digit and may contain only letters, digits, '.', '_', '-'")
	errPasswordShort  = fmt.Errorf("webauth: password must be at least %d bytes", MinPasswordLen)
	errPasswordLong   = fmt.Errorf("webauth: password must be at most %d bytes", MaxPasswordLen)
	errPasswordNUL    = errors.New("webauth: password must not contain NUL bytes")
)

// dummyHash is a fixed, valid bcrypt digest at DefaultCost of a non-secret
// constant string. It exists so DummyVerifyPassword burns the same CPU time
// as VerifyPassword does for valid-shaped passwords, keeping login timing
// uniform between known and unknown usernames.
const dummyHash = "$2a$10$zo7hzTNAQmOfCxwUoR2oA.65YXv9G1XvEAZhPIjVs6WJZCM5vF11y"

// NormalizeUsername trims ASCII whitespace from both ends of s, lowercases
// ASCII letters, and validates the result. The normalized username must be
// 1-64 ASCII bytes, start with an ASCII letter or digit, and contain only
// ASCII letters, digits, '.', '_', and '-' afterwards.
//
// The returned error never contains the submitted input.
func NormalizeUsername(s string) (string, error) {
	s = strings.Trim(s, " \t\n\v\f\r")
	if len(s) == 0 {
		return "", errUsernameEmpty
	}
	if len(s) > MaxUsernameLen {
		return "", errUsernameLength
	}
	for i := 0; i < len(s); i++ {
		if !usernameByteOK(s[i], i == 0) {
			return "", errUsernameChars
		}
	}
	return strings.ToLower(s), nil
}

// ValidatePassword reports whether password is acceptable for hashing or
// verification. Passwords are measured in raw bytes, keep all bytes as-is
// (including spaces, which are neither trimmed nor collapsed), must be
// 12-72 bytes long, and must not contain an embedded NUL. Length and NUL
// checks run before bcrypt hashing or verification.
//
// The returned error never contains the submitted input.
func ValidatePassword(password string) error {
	if len(password) < MinPasswordLen {
		return errPasswordShort
	}
	if len(password) > MaxPasswordLen {
		return errPasswordLong
	}
	if strings.IndexByte(password, 0x00) >= 0 {
		return errPasswordNUL
	}
	return nil
}

// HashPassword validates password and returns its bcrypt hash at DefaultCost.
func HashPassword(password string) (string, error) {
	if err := ValidatePassword(password); err != nil {
		return "", err
	}
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", fmt.Errorf("webauth: hashing password failed: %w", err)
	}
	return string(h), nil
}

// VerifyPassword reports whether password matches the stored bcrypt hash.
// Invalid-shaped passwords (wrong length or containing NUL) are rejected
// before any bcrypt work; malformed or non-matching hashes simply return
// false. The result does not distinguish hash malformation from mismatch.
func VerifyPassword(hash, password string) bool {
	if ValidatePassword(password) != nil {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

// DummyVerifyPassword performs the same bcrypt work VerifyPassword would do
// for a valid-shaped password, against a fixed valid hash, and discards the
// result. Invalid-shaped passwords return immediately without bcrypt work,
// mirroring VerifyPassword. Use it for unknown or disabled accounts.
func DummyVerifyPassword(password string) {
	if ValidatePassword(password) != nil {
		return
	}
	_ = bcrypt.CompareHashAndPassword([]byte(dummyHash), []byte(password))
}

func isAlnum(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func usernameByteOK(b byte, first bool) bool {
	if isAlnum(b) {
		return true
	}
	return !first && (b == '.' || b == '_' || b == '-')
}
