// safeHttpUrl returns a navigable http(s) URL or null. It rejects
// credential-bearing URLs and non-http schemes so an untrusted pr.url is
// never rendered as an active link (the same Web Console contract the
// retired static console enforced).
export function safeHttpUrl(raw?: unknown): string | null {
  if (typeof raw !== 'string' || !/^https?:\/\//i.test(raw)) return null
  try {
    const url = new URL(raw)
    if ((url.protocol !== 'http:' && url.protocol !== 'https:') || url.username || url.password) return null
    return url.href
  } catch {
    return null
  }
}

export function safePRUrl(pr?: { url?: string } | null): string | null {
  return safeHttpUrl(pr?.url)
}
