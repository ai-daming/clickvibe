import { describe, expect, it } from 'vitest'
import { formatRepoDraft, loadRepoDraft, parseRepoDraft, repoSaveFailure, repoSaveRequest } from './repo-draft'

describe('repository configuration drafts', () => {
  it('projects hot fields and nested role bindings, including empty, false, and zero values, without delegate_pi', () => {
    const editable = {
      enabled: false,
      merge_policy: 'manual',
      max_workers_per_task: 4,
      worker_turn_timeout_minutes: 90,
      max_consecutive_design_trips: 0,
      required_label: '',
      github_comment_feedback: false,
      roles: {
        lead: {
          backend: 'codex',
          model: 'lead-model',
          sandbox: 'workspace-write',
          timeout_seconds: 0,
          fetch_min_interval_seconds: 0,
        },
        worker: {
          backend: 'codex',
          model: 'm',
          sandbox: 'workspace-write',
        },
        reviewer: {
          backend: 'claude',
          model: 'r',
          sandbox: 'read-only',
        },
      },
    }
    const delegatePi = { provider: 'p', model: 'd' }
    const snapshot = {
      ...editable,
      repo: 'owner/name',
      gh_config_dir: '/private',
      base_branch: 'main',
      protected_branches: ['release/**', 'main'],
      control_token: 'secret',
      roles: {
        lead: { ...editable.roles.lead, credentials: 'secret', delegate_pi: delegatePi },
        worker: { ...editable.roles.worker, credentials: 'secret', delegate_pi: delegatePi },
        reviewer: { ...editable.roles.reviewer, credentials: 'secret', delegate_pi: delegatePi },
      },
    }
    const draft = loadRepoDraft({ config: snapshot, etag: '"loaded"' })
    expect(draft.defaultBranch).toBe('main')
    expect(draft.protectedBranches).toEqual(['release/**', 'main'])
    expect(parseRepoDraft(formatRepoDraft(snapshot))).toEqual(editable)
    expect(formatRepoDraft(snapshot)).not.toContain('delegate_pi')
    expect(repoSaveRequest({ ...draft, text: '{"required_label":"new"}' })).toEqual({
      etag: '"loaded"',
      override: { required_label: 'new' },
    })
    const edited = { ...editable, required_label: 'new' }
    expect(repoSaveRequest({ ...draft, text: JSON.stringify(edited) })).toEqual({
      etag: '"loaded"',
      override: edited,
    })
    expect(() => parseRepoDraft('{"protected_branches":["main"]}')).toThrow('supported hot override fields')
    expect(() => parseRepoDraft(JSON.stringify(snapshot))).toThrow('supported hot override fields')
    expect(() => parseRepoDraft('{"roles":{"worker":{"credentials":"secret"}}}')).toThrow(
      'supported hot override fields',
    )
    for (const role of ['lead', 'worker', 'reviewer']) {
      expect(() => parseRepoDraft(JSON.stringify({ roles: { [role]: { delegate_pi: delegatePi } } }))).toThrow(
        'supported hot override fields',
      )
    }
    expect(() => parseRepoDraft('{')).toThrow('valid JSON')
  })

  it('allows lead timeout fields with explicit zero, non-zero, and omitted values', () => {
    const omitted = { roles: { lead: { backend: 'codex' } } }
    expect(JSON.parse(formatRepoDraft(omitted))).toEqual({ roles: { lead: { backend: 'codex' } } })
    expect(parseRepoDraft(JSON.stringify(omitted))).toEqual(omitted)
    for (const [timeout_seconds, fetch_min_interval_seconds] of [
      [0, 0],
      [120, 30],
    ]) {
      const config = { roles: { lead: { timeout_seconds, fetch_min_interval_seconds } } }
      expect(JSON.parse(formatRepoDraft(config))).toEqual(config)
      expect(parseRepoDraft(JSON.stringify(config))).toEqual(config)
      expect(repoSaveRequest({ ...loadRepoDraft({ config, etag: '"lead"' }), text: JSON.stringify(config) })).toEqual({
        etag: '"lead"',
        override: config,
      })
    }
  })

  it('filters and rejects lead timeout fields on worker and reviewer roles', () => {
    const timeoutFields = { timeout_seconds: 10, fetch_min_interval_seconds: 5 }
    expect(
      JSON.parse(
        formatRepoDraft({
          roles: {
            worker: { backend: 'codex', ...timeoutFields },
            reviewer: { backend: 'claude', ...timeoutFields },
          },
        }),
      ),
    ).toEqual({ roles: { worker: { backend: 'codex' }, reviewer: { backend: 'claude' } } })
    for (const role of ['worker', 'reviewer']) {
      for (const [field, value] of Object.entries(timeoutFields)) {
        expect(() => parseRepoDraft(JSON.stringify({ roles: { [role]: { [field]: value } } }))).toThrow(
          'supported hot override fields',
        )
      }
    }
  })

  it('preserves a conflicted draft and requires explicit changes to the refreshed configuration', () => {
    const original = loadRepoDraft({ etag: '"first"', config: { enabled: true, max_workers_per_task: 2 } })
    const edit = { ...original, text: '{"enabled":false,"max_workers_per_task":2}' }
    expect(repoSaveRequest(edit)).toEqual({ etag: '"first"', override: { enabled: false, max_workers_per_task: 2 } })
    const conflict = repoSaveFailure(edit, 409, 'Save repository configuration failed (HTTP 409). ETag changed.')
    expect(conflict.text).toBe(edit.text)
    expect(conflict.conflict).toContain('ETag changed')
    expect(repoSaveRequest(conflict)).toBeUndefined()

    const refreshed = loadRepoDraft({ etag: '"new"', config: { enabled: true, max_workers_per_task: 8 } }, conflict)
    expect(refreshed.previous).toBe(edit.text)
    expect(refreshed.conflict).toBeUndefined()
    expect(repoSaveRequest(refreshed)).toBeUndefined()
    expect(repoSaveRequest({ ...refreshed, text: '{"enabled":false,"max_workers_per_task":8}' })).toEqual({
      etag: '"new"',
      override: { enabled: false, max_workers_per_task: 8 },
    })
  })

  it.each([400, 500, undefined])('retains the original editable draft for save failure %s', (status) => {
    const draft = { ...loadRepoDraft({ etag: '"first"', config: { enabled: true } }), text: '{"enabled":false}' }
    expect(repoSaveFailure(draft, status, 'safe cause')).toBe(draft)
  })
})
