import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import {
  applyEditsToRaw,
  editsFromRaw,
  type ConfigEdits,
  type RawOverrides,
  type RepoRole,
} from '../src/client/repo-config.ts'

function setField(
  edit: ConfigEdits,
  role: RepoRole,
  field: 'backend' | 'model' | 'thinking',
  value: string,
): ConfigEdits {
  return { ...edit, roles: { ...edit.roles, [role]: { ...edit.roles[role], [field]: { mode: 'set', value } } } }
}

function inheritField(edit: ConfigEdits, role: RepoRole, field: 'backend' | 'model' | 'thinking'): ConfigEdits {
  return { ...edit, roles: { ...edit.roles, [role]: { ...edit.roles[role], [field]: { mode: 'inherit', value: '' } } } }
}

function inheritRole(edit: ConfigEdits, role: RepoRole): ConfigEdits {
  return { ...edit, roles: { ...edit.roles, [role]: { ...edit.roles[role], inherit: true } } }
}

describe('raw overrides merge semantics (#196)', () => {
  const latest: RawOverrides = {
    role_models: {
      // Partial entry: ONLY thinking overridden — must round-trip exactly.
      intake: { thinking: 'high' },
      // Existing override with explicit backend-default model (must be preserved, not trimmed).
      worker: { backend: 'codex', model: '' },
    },
    // Unrelated raw override fields that must survive any role-only edit.
    auto_discovery: { enabled: true, poll_seconds: 60 },
    concurrency: { slots: 4 },
  }

  it('initializes edits from the RAW overrides (not effective values) and round-trips untouched documents', () => {
    const edits = editsFromRaw(latest)
    assert.deepEqual(edits.roles.intake.backend, { mode: 'inherit', value: '' })
    assert.deepEqual(edits.roles.intake.model, { mode: 'inherit', value: '' })
    assert.deepEqual(edits.roles.intake.thinking, { mode: 'set', value: 'high' })
    // Explicit model "" (backend default) is preserved as an explicit value.
    assert.deepEqual(edits.roles.worker.model, { mode: 'set', value: '' })
    assert.equal(edits.mergePolicy.mode, 'inherit') // no raw merge_policy → inherit
    // No-op edit round-trips the latest raw document exactly.
    const initial = editsFromRaw(latest)
    assert.deepEqual(applyEditsToRaw(latest, edits, initial), {
      role_models: { intake: { thinking: 'high' }, worker: { backend: 'codex', model: '' } },
      auto_discovery: { enabled: true, poll_seconds: 60 },
      concurrency: { slots: 4 },
    })
  })

  it('applies only the user difference onto the latest raw document, preserving unrelated fields', () => {
    const initial = editsFromRaw(latest)
    let edits = setField({ ...initial, mergePolicy: { mode: 'set', value: 'manual' } }, 'reviewer', 'backend', 'claude')
    edits = setField(edits, 'reviewer', 'model', 'claude-sonnet-4-5')
    edits = inheritField(edits, 'intake', 'thinking')
    const payload = applyEditsToRaw(latest, edits, initial)
    // The only overridden intake field was inherited away → role entry collapses.
    assert.equal(payload.role_models?.intake, undefined)
    assert.deepEqual(payload.role_models?.worker, { backend: 'codex', model: '' }) // untouched + explicit "" kept
    assert.deepEqual(payload.role_models?.reviewer, { backend: 'claude', model: 'claude-sonnet-4-5' })
    assert.equal(payload.merge_policy, 'manual')
    assert.deepEqual(payload.auto_discovery, { enabled: true, poll_seconds: 60 })
    assert.deepEqual(payload.concurrency, { slots: 4 })
  })

  it('untouched roles keep their LATEST raw state (including explicit null markers) even if it drifted from the initial draft', () => {
    const initial = editsFromRaw(latest)
    // Concurrent drift: another session removed worker's model and explicitly marked reviewer null.
    const drifted: RawOverrides = {
      ...latest,
      role_models: { ...latest.role_models, worker: { backend: 'codex' }, reviewer: null },
    }
    // Our user only edits intake (inherit thinking).
    const payload = applyEditsToRaw(drifted, inheritField(initial, 'intake', 'thinking'), initial)
    assert.equal(payload.role_models?.intake, undefined)
    // Untouched roles survive exactly as they are in the LATEST document.
    assert.deepEqual(payload.role_models?.worker, { backend: 'codex' })
    assert.deepEqual(payload.role_models?.reviewer, null) // explicit null marker preserved
    assert.deepEqual(payload.auto_discovery, { enabled: true, poll_seconds: 60 })
  })

  it('role-level inherit removes the entry; policy inherit removes merge_policy', () => {
    const withPolicy: RawOverrides = { ...latest, merge_policy: 'auto-if-green' }
    const initial = editsFromRaw(withPolicy)
    assert.equal(initial.mergePolicy.mode, 'set')
    const edits = inheritRole({ ...initial, mergePolicy: { mode: 'inherit', value: '' } }, 'worker')
    const payload = applyEditsToRaw(withPolicy, edits, initial)
    assert.equal(payload.role_models?.worker, undefined)
    assert.deepEqual(payload.role_models?.intake, { thinking: 'high' }) // untouched raw role preserved verbatim
    assert.equal(payload.merge_policy, undefined)
    assert.deepEqual(payload.auto_discovery, { enabled: true, poll_seconds: 60 })
  })

  it('an overridden role whose fields are all inherited collapses to role inherit (no empty entries)', () => {
    const onlyThinking: RawOverrides = { role_models: { orchestrator: { thinking: 'low' } } }
    const initial = editsFromRaw(onlyThinking)
    const payload = applyEditsToRaw(onlyThinking, inheritField(initial, 'orchestrator', 'thinking'), initial)
    assert.deepEqual(payload.role_models, {})
  })

  it('empty raw model value is a set operation that survives round-trip (never coerced to inherit)', () => {
    const initial = editsFromRaw({})
    const edited = setField(initial, 'worker', 'model', '') // explicit backend default
    const payload = applyEditsToRaw({}, edited, initial)
    assert.deepEqual(payload.role_models?.worker, { model: '' })
    const roundTripInitial = editsFromRaw(payload)
    assert.deepEqual(applyEditsToRaw(payload, roundTripInitial, roundTripInitial), payload)
  })
})
