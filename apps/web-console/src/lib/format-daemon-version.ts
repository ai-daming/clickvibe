const NUMERIC_VERSION = /^[vV]?(\d+(?:\.\d+)*(?:[-+]\S+)?)$/

export function formatDaemonVersion(raw: string): string {
  const version = raw.trim()
  const match = NUMERIC_VERSION.exec(version)
  return match === null ? version : `v${match[1]}`
}
