// #1087 model-only helpers for IdentityModelFields. Browser-side mirrors of
// the Go wire shape checks in apps/internal/protocol/identity.go
// (ValidIdentityCLI / ValidIdentityModel / ValidIdentityEffort) so the user
// sees the same shape refusal the Server applies at save time — clearly
// labelled shape-only, never capability validation: whether a Runner
// actually offers a CLI, model or effort level is a dispatch-time capability
// question this module deliberately leaves out. Real availability comes from
// the observed #1079 CLI / model-catalog facts in identityCLIObservation.ts.
// The Server's authoritative capability gate runs on the write itself and
// answers 422 (see api/capabilityFailure.ts); callers must not present
// anything here as pre-save pair validation.


// Mirrors protocol.ValidIdentityCLI: ^[a-z0-9][a-z0-9._-]{0,63}$.
const CLI_RE = /^[a-z0-9][a-z0-9._-]{0,63}$/

export function validIdentityCLI(s: string): boolean {
  return CLI_RE.test(s)
}

// Mirrors protocol.ValidIdentityModel: at most one '/', each part
// ^[A-Za-z0-9][A-Za-z0-9._-]*$, whole token at most 128 bytes.
export function validIdentityModel(s: string): boolean {
  if (s === '' || s.length > 128) return false
  const parts = s.split('/')
  if (parts.length > 2) return false
  return parts.every(
    (p) => p !== '' && /^[A-Za-z0-9][A-Za-z0-9._-]*$/.test(p),
  )
}

// Mirrors protocol.ValidIdentityEffort: ^[a-z][a-z0-9_-]{0,63}$.
export function validIdentityEffort(s: string): boolean {
  return /^[a-z][a-z0-9_-]{0,63}$/.test(s)
}
