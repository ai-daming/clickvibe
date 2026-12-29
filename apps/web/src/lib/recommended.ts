import type { Message } from '../api/types'

// #1065: the single read-side recommendation guard for the console. The
// recommendation is valid only when it is written exactly like one of the
// offered options; anything else (absent field, whitespace, stale value,
// options-less comment) renders no recommendation at all. Nothing here
// invents a recommendation from text.
export function recommendedOf(message: Message, options: string[]): string {
  const raw = typeof message.recommended_option === 'string' ? message.recommended_option.trim() : ''
  return raw !== '' && options.includes(raw) ? raw : ''
}

export const recommendedLabel = '★推荐'
