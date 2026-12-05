import { expect, it } from 'vitest'
import {
  appendRunLogWindow,
  emptyRunLogWindow,
  RUN_LOG_PAGE_SIZE,
  RUN_LOG_WINDOW_BYTES,
  windowEnd,
} from './run-log-window'

it('retains an absolute contiguous suffix with a row limit', () => {
  const batch = Array.from({ length: RUN_LOG_PAGE_SIZE }, (_, index) => ({ raw: String(index), bytes: 3 }))
  const first = appendRunLogWindow(emptyRunLogWindow, 0, batch)
  const next = appendRunLogWindow(first, RUN_LOG_PAGE_SIZE, [{ raw: 'last', bytes: 4 }])
  expect(next).toMatchObject({ start: 1, bytes: (RUN_LOG_PAGE_SIZE - 1) * 3 + 4 })
  expect(next.lines).toHaveLength(RUN_LOG_PAGE_SIZE)
  expect(next.lines[0]?.raw).toBe('1')
  expect(next.lines.at(-1)?.raw).toBe('last')
  expect(windowEnd(next)).toBe(RUN_LOG_PAGE_SIZE + 1)
  expect(() => appendRunLogWindow(next, 1, batch)).toThrow('not contiguous')
})

it('bounds normal bytes and retains a lone oversized record until a newer one arrives', () => {
  const normal = { raw: 'normal', bytes: RUN_LOG_WINDOW_BYTES / 2 + 1 }
  const oversized = { raw: 'oversized', bytes: RUN_LOG_WINDOW_BYTES + 1 }
  const first = appendRunLogWindow(emptyRunLogWindow, 0, [normal, normal])
  expect(first).toEqual({ start: 1, lines: [normal], bytes: normal.bytes })
  const second = appendRunLogWindow(first, 2, [oversized])
  expect(second).toEqual({ start: 2, lines: [oversized], bytes: oversized.bytes })
  expect(appendRunLogWindow(second, 3, [normal])).toEqual({ start: 3, lines: [normal], bytes: normal.bytes })
})
