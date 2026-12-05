export const RUN_LOG_PAGE_SIZE = 200
export const RUN_LOG_WINDOW_BYTES = 2 * 1024 * 1024

export interface RunLogLine {
  raw: string
  bytes: number
}

export interface RunLogWindow {
  start: number
  lines: readonly RunLogLine[]
  bytes: number
}

export const emptyRunLogWindow: RunLogWindow = { start: 0, lines: [], bytes: 0 }

export function windowEnd(window: RunLogWindow) {
  return window.start + window.lines.length
}

export function appendRunLogWindow(window: RunLogWindow, offset: number, lines: readonly RunLogLine[]): RunLogWindow {
  if (offset !== windowEnd(window)) throw new Error('The run log page is not contiguous with the current window.')
  const combined = [...window.lines, ...lines]
  let bytes = window.bytes + lines.reduce((total, line) => total + line.bytes, 0)
  let first = Math.max(0, combined.length - RUN_LOG_PAGE_SIZE)
  for (let index = 0; index < first; index++) bytes -= combined[index]!.bytes
  // Keep one scanner-supported oversized line intact when it is the newest row.
  while (first + 1 < combined.length && bytes > RUN_LOG_WINDOW_BYTES) bytes -= combined[first++]!.bytes
  return { start: window.start + first, lines: combined.slice(first), bytes }
}
