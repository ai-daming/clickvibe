/**
 * Client-side mirrors of the daemon's credential rules
 * (apps/daemon/internal/webauth/password.go).
 *
 * The daemon remains authoritative: these checks only fail fast so invalid
 * submissions never reach the wire, and every reported problem names the
 * violated rule instead of echoing the submitted value.
 */

export const USERNAME_MAX_BYTES = 64
export const PASSWORD_MIN_BYTES = 12
export const PASSWORD_MAX_BYTES = 72

/** ASCII whitespace exactly as trimmed by Go's `strings.Trim(s, " \t\n\v\f\r")`. */
const ASCII_WHITESPACE = ' \t\n\v\f\r'

export type UsernameProblem = 'empty' | 'too_long' | 'invalid_chars'
export type PasswordProblem = 'empty' | 'too_short' | 'too_long' | 'contains_nul'

function byteLength(value: string): number {
  return new TextEncoder().encode(value).length
}

function trimAscii(value: string): string {
  let start = 0
  let end = value.length
  while (start < end && ASCII_WHITESPACE.includes(value.charAt(start))) start++
  while (end > start && ASCII_WHITESPACE.includes(value.charAt(end - 1))) end--
  return value.slice(start, end)
}

/** Which username rule the daemon would reject this value with; null when acceptable. */
export function usernameProblem(raw: string): UsernameProblem | null {
  const trimmed = trimAscii(raw)
  if (trimmed.length === 0) return 'empty'
  if (byteLength(trimmed) > USERNAME_MAX_BYTES) return 'too_long'
  return /^[A-Za-z0-9][A-Za-z0-9._-]*$/.test(trimmed) ? null : 'invalid_chars'
}

/**
 * Mirrors `webauth.ValidatePassword`: passwords are measured in raw bytes,
 * keep all bytes as-is (spaces are neither trimmed nor collapsed), must be
 * 12-72 bytes long, and must not contain an embedded NUL. The 'empty' case is
 * split out of 'too_short' only for clearer UI copy; the daemon treats it as
 * too short.
 */
export function passwordProblem(password: string): PasswordProblem | null {
  if (password.length === 0) return 'empty'
  if (byteLength(password) < PASSWORD_MIN_BYTES) return 'too_short'
  if (byteLength(password) > PASSWORD_MAX_BYTES) return 'too_long'
  if (password.includes('\0')) return 'contains_nul'
  return null
}

/** Safe, single-line guidance for a username rule; never echoes the input. */
export function describeUsernameProblem(problem: UsernameProblem): string {
  switch (problem) {
    case 'empty':
      return 'Enter a username.'
    case 'too_long':
      return `Usernames may be at most ${USERNAME_MAX_BYTES} characters.`
    case 'invalid_chars':
      return 'Usernames start with a letter or digit and may contain only letters, digits, ".", "_" and "-".'
  }
}

/** Safe, single-line guidance for a password rule; never echoes the input. */
export function describePasswordProblem(problem: PasswordProblem): string {
  switch (problem) {
    case 'empty':
      return 'Enter a password.'
    case 'too_short':
      return `Passwords must be at least ${PASSWORD_MIN_BYTES} UTF-8 bytes.`
    case 'too_long':
      return `Passwords may be at most ${PASSWORD_MAX_BYTES} UTF-8 bytes.`
    case 'contains_nul':
      return 'Passwords must not contain NUL characters.'
  }
}

export function validateUsername(username: string): string | null {
  const issue = usernameProblem(username)
  return issue === null ? null : describeUsernameProblem(issue)
}

export function validateNewPassword(password: string, confirmation: string): string | null {
  const issue = passwordProblem(password)
  if (issue !== null) return describePasswordProblem(issue)
  return password === confirmation ? null : 'Passwords must match.'
}
