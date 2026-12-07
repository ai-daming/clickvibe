import { describe, expect, it } from 'vitest'

import {
  describePasswordProblem,
  describeUsernameProblem,
  PASSWORD_MAX_BYTES,
  PASSWORD_MIN_BYTES,
  passwordProblem,
  USERNAME_MAX_BYTES,
  usernameProblem,
  validateNewPassword,
} from './validation'

describe('usernameProblem', () => {
  it('accepts the daemon’s ASCII username format and surrounding ASCII whitespace', () => {
    expect(usernameProblem('  Alice.Doe  ')).toBeNull()
    expect(usernameProblem('\t\nADMIN\r')).toBeNull()
    expect(usernameProblem('A_9-x.Y')).toBeNull()
  })

  it('accepts the 64-byte boundary and rejects 65 bytes', () => {
    expect(usernameProblem('a'.repeat(64))).toBeNull()
    expect(usernameProblem('a'.repeat(65))).toBe('too_long')
  })

  it('rejects empty usernames after trimming', () => {
    expect(usernameProblem('')).toBe('empty')
    expect(usernameProblem('   ')).toBe('empty')
  })

  it.each(['.leading', '_leading', '-leading', 'has space', 'a/b', 'a:b', 'üser', '用户', 'Kuser'])(
    'rejects characters outside the daemon username format in %s',
    (username) => expect(usernameProblem(username)).toBe('invalid_chars'),
  )
})

describe('passwordProblem', () => {
  it('accepts the 12-72 byte range with all bytes preserved', () => {
    expect(passwordProblem('a'.repeat(12))).toBeNull()
    expect(passwordProblem('a'.repeat(72))).toBeNull()
    // Spaces are neither trimmed nor collapsed.
    expect(passwordProblem('  12-bytes  ')).toBeNull()
    expect(passwordProblem('two    words')).toBeNull()
    expect(passwordProblem('ünïcödé-pass')).toBeNull()
  })

  it('splits empty from too short and reports the byte limits', () => {
    expect(passwordProblem('')).toBe('empty')
    expect(passwordProblem('a'.repeat(11))).toBe('too_short')
    expect(passwordProblem('a'.repeat(73))).toBe('too_long')
  })

  it('rejects embedded NUL bytes even inside the length range', () => {
    expect(passwordProblem('a'.repeat(6) + '\0' + 'b'.repeat(6))).toBe('contains_nul')
  })

  it('measures multi-byte characters in raw bytes', () => {
    // 'ü' is two UTF-8 bytes: 8 chars but 12 bytes, exactly at the minimum.
    expect(passwordProblem('ü'.repeat(6))).toBeNull()
    expect(passwordProblem('ü'.repeat(5))).toBe('too_short')
    // 36 'ü' chars = 72 bytes, at the maximum.
    expect(passwordProblem('ü'.repeat(36))).toBeNull()
    expect(passwordProblem('ü'.repeat(37))).toBe('too_long')
  })
})

describe('guidance helpers', () => {
  it('describe name rules without echoing the submitted value', () => {
    expect(describeUsernameProblem('empty')).toBe('Enter a username.')
    expect(describeUsernameProblem('too_long')).toContain(String(USERNAME_MAX_BYTES))
    expect(describeUsernameProblem('invalid_chars')).toContain('letter or digit')
  })

  it('describe password rules with the daemon limits', () => {
    expect(describePasswordProblem('empty')).toBe('Enter a password.')
    expect(describePasswordProblem('too_short')).toContain(String(PASSWORD_MIN_BYTES))
    expect(describePasswordProblem('too_long')).toContain(String(PASSWORD_MAX_BYTES))
    expect(describePasswordProblem('contains_nul')).toContain('NUL')
  })

  it('keeps every guidance message single-line and bounded', () => {
    for (const problem of ['empty', 'too_short', 'too_long', 'contains_nul'] as const) {
      const message = describePasswordProblem(problem)
      expect(message).not.toMatch(/\n/)
      expect(message.length).toBeLessThanOrEqual(280)
    }
  })
})

it('validates UTF-8 byte count and exact password confirmation', () => {
  expect(validateNewPassword('😀😀😀', '😀😀😀')).toBeNull()
  expect(validateNewPassword('😀😀x', '😀😀x')).toContain('12 UTF-8 bytes')
  expect(validateNewPassword('😀'.repeat(19), '😀'.repeat(19))).toContain('72 UTF-8 bytes')
  expect(validateNewPassword('valid password\0', 'valid password\0')).toContain('NUL')
  expect(validateNewPassword(' leading space', 'leading space')).toBe('Passwords must match.')
})
