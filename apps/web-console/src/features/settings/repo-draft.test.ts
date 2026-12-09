import { describe, expect, it } from 'vitest'
import { formatRepoDraft, loadRepoDraft, parseRepoDraft, repoSaveFailure, repoSaveRequest } from './repo-draft'

describe('repository configuration drafts', () => {
  it('projects hot fields and nested role bindings, including empty, false, and zero values', () => {
    const editable = {
      enabled: false,
      merge_policy: 'manual',
      max_workers_per_task: 4,
      worker_turn_timeout_minutes: 90,
      max_consecutive_design_trips: 0,
      required_label: '',
      github_comment_feedback: false,
      roles: {
        worker: {
          backend: 'codex',
          model: 'm',
          sandbox: 'workspace-write',
          delegate_pi: { provider: 'p', model: 'd' },
        },
      },
    }
    const snapshot = {
      ...editable,
      repo: 'owner/name',
      gh_config_dir: '/private',
      base_branch: 'main',
      protected_branches: ['release/**', 'main'],
      control_token: 'secret',
      roles: { worker: { ...editable.roles.worker, credentials: 'secret' } },
    }
    const draft = loadRepoDraft({ config: snapshot, etag: '"loaded"' })
    expect(draft.defaultBranch).toBe('main')
    expect(draft.protectedBranches).toEqual(['release/**', 'main'])
    expect(parseRepoDraft(formatRepoDraft(snapshot))).toEqual(editable)
    expect(repoSaveRequest({ ...draft, text: '{"required_label":"new"}' })).toEqual({
      etag: '"loaded"',
      override: { required_label: 'new' },
    })
    expect(() => parseRepoDraft('{"protected_branches":["main"]}')).toThrow('supported hot override fields')
    expect(() => parseRepoDraft(JSON.stringify(snapshot))).toThrow('supported hot override fields')
    expect(() => parseRepoDraft('{"roles":{"worker":{"credentials":"secret"}}}')).toThrow(
      'supported hot override fields',
    )
    expect(() => parseRepoDraft('{')).toThrow('valid JSON')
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
