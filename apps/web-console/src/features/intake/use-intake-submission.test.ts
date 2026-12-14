import { beforeEach, describe, expect, it, vi } from 'vitest'
import type { Input, Session } from './intake-api'
import {
  createIntakeSubmission,
  createIntakeSubmissionBridge,
  type IntakeSend,
  verifyPending,
} from './use-intake-submission'

const { getIntakeMock, getIntakesMock, postIntakeMock, postInputMock } = vi.hoisted(() => ({
  getIntakeMock: vi.fn(),
  getIntakesMock: vi.fn(),
  postIntakeMock: vi.fn(),
  postInputMock: vi.fn(),
}))

vi.mock('./intake-api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('./intake-api')>()
  return {
    ...actual,
    getIntake: getIntakeMock,
    getIntakes: getIntakesMock,
    postIntake: postIntakeMock,
    postInput: postInputMock,
  }
})

function serverSession(overrides: Partial<Session>): Session {
  return {
    id: 's1',
    repo: 'acme/app',
    revision: 4,
    status: 'collecting',
    actions: ['confirm'],
    ...overrides,
  }
}

const sessionSend: IntakeSend = {
  sessionId: 's1',
  input: { id: 'i1', kind: 'confirm', revision: 4 },
}

const createSend: IntakeSend = {
  repo: 'acme/app',
  input: { id: 'i2', kind: 'message', text: '修登录超时' },
}

describe('pending verification before replay', () => {
  beforeEach(() => {
    getIntakeMock.mockReset()
    getIntakesMock.mockReset()
  })

  it('treats an input whose message id already exists as accepted, regardless of text', async () => {
    getIntakesMock.mockResolvedValue([serverSession({ messages: [{ id: 'i2', role: 'user', text: '完全不同的话' }] })])
    const result = await verifyPending(createSend)
    expect(result.kind).toBe('accepted')
    if (result.kind === 'accepted') expect(result.session.id).toBe('s1')
    expect(getIntakesMock).toHaveBeenCalledTimes(1)
  })

  it('accepts a pure-attachment replay by id even without any text', async () => {
    getIntakesMock.mockResolvedValue([
      serverSession({
        messages: [{ id: 'i2', role: 'user', text: '', attachments: [{ id: 'mat_1', name: 'a.png' }] }],
      }),
    ])
    expect((await verifyPending(createSend)).kind).toBe('accepted')
  })

  it('allows a replay when the same text exists under a different input id', async () => {
    getIntakesMock.mockResolvedValue([
      serverSession({ messages: [{ id: 'other', role: 'user', text: ' 修登录超时 ' }] }),
    ])
    expect(await verifyPending(createSend)).toEqual({ kind: 'ok' })
  })

  it('marks the check unreadable when the read fails instead of clearing pending', async () => {
    getIntakesMock.mockRejectedValue(new Error('network down'))
    const result = await verifyPending(createSend)
    expect(result.kind).toBe('unreadable')
  })

  it('marks the check unreadable when the session read fails', async () => {
    getIntakeMock.mockRejectedValue(new Error('network down'))
    expect((await verifyPending(sessionSend)).kind).toBe('unreadable')
  })

  it('accepts a session input whose message id already exists', async () => {
    getIntakeMock.mockResolvedValue(serverSession({ messages: [{ id: 'i1', role: 'user', text: '确认' }] }))
    expect((await verifyPending(sessionSend)).kind).toBe('accepted')
  })

  it('rejects a replay when the session moved past the bound revision', async () => {
    getIntakeMock.mockResolvedValue(serverSession({ revision: 9 }))
    const result = await verifyPending(sessionSend)
    expect(result.kind).toBe('blocked')
    if (result.kind === 'blocked') expect(result.reason).toContain('更新')
    expect(getIntakeMock).toHaveBeenCalledWith('s1')
  })

  it('rejects a replay when the session no longer accepts inputs', async () => {
    getIntakeMock.mockResolvedValue(serverSession({ status: 'cancelled' }))
    const result = await verifyPending(sessionSend)
    expect(result.kind).toBe('blocked')
    if (result.kind === 'blocked') expect(result.reason).toContain('不再适用')
  })

  it('allows the replay when status and revision still match', async () => {
    getIntakeMock.mockResolvedValue(serverSession({ status: 'awaiting_confirmation' }))
    expect(await verifyPending(sessionSend)).toEqual({ kind: 'ok' })
  })

  it('blocks an action input whose kind is no longer offered by the session', async () => {
    getIntakeMock.mockResolvedValue(serverSession({ status: 'collecting', actions: [] }))
    const result = await verifyPending(sessionSend)
    expect(result.kind).toBe('blocked')
    if (result.kind === 'blocked') expect(result.reason).toContain('刷新')
  })
})

function networkFailure(): unknown {
  return { kind: 'network', cause: 'fetch failed' }
}

function makeHooks() {
  const saved: Array<[Session, Input]> = []
  const conflicts: number[] = []
  const errors: Array<string | null> = []
  const clearedDrafts: IntakeSend[] = []
  return {
    saved,
    conflicts,
    errors,
    clearedDrafts,
    hooks: {
      onSaved: (session: Session, input: Input) => saved.push([session, input]),
      onConflict: () => conflicts.push(conflicts.length),
      clearSentDraft: (send: IntakeSend) => clearedDrafts.push(send),
      setBusy: () => {},
      setPending: () => {},
      setError: (error: string | null) => errors.push(error),
    },
  }
}

describe('retry under the shared busy lock', () => {
  beforeEach(() => {
    getIntakeMock.mockReset()
    getIntakesMock.mockReset()
    postIntakeMock.mockReset()
    postInputMock.mockReset()
  })

  it('replays once after a network-failed first POST and lands onSaved', async () => {
    const ctx = makeHooks()
    const controller = createIntakeSubmission(ctx.hooks)
    postIntakeMock.mockRejectedValueOnce(networkFailure()).mockResolvedValueOnce({
      data: serverSession({ messages: [{ id: 'i2', role: 'user', text: '修登录超时' }] }),
    })
    getIntakesMock.mockResolvedValue([serverSession({})])
    expect(await controller.send(createSend)).toBe(false)
    expect(controller.pending).toBe(true)
    expect(await controller.retry()).toBe(true)
    expect(postIntakeMock).toHaveBeenCalledTimes(2)
    expect(ctx.saved.map(([, input]) => input.id)).toEqual(['i2'])
    expect(controller.pending).toBe(false)
    expect(ctx.clearedDrafts).toHaveLength(1)
  })

  it('treats a retry that finds the input already accepted as success without a second POST', async () => {
    const ctx = makeHooks()
    const controller = createIntakeSubmission(ctx.hooks)
    postIntakeMock.mockRejectedValueOnce(networkFailure())
    getIntakesMock.mockResolvedValue([serverSession({ messages: [{ id: 'i2', role: 'user', text: '修登录超时' }] })])
    await controller.send(createSend)
    expect(await controller.retry()).toBe(true)
    expect(postIntakeMock).toHaveBeenCalledTimes(1)
    expect(ctx.saved.map(([session]) => session.id)).toEqual(['s1'])
    expect(ctx.clearedDrafts).toHaveLength(1)
  })

  it('keeps the submission pending when the verification read fails', async () => {
    const ctx = makeHooks()
    const controller = createIntakeSubmission(ctx.hooks)
    postIntakeMock.mockRejectedValueOnce(networkFailure())
    getIntakesMock.mockRejectedValueOnce(new Error('network down'))
    await controller.send(createSend)
    expect(await controller.retry()).toBe(false)
    expect(controller.pending).toBe(true)
    expect(ctx.errors[ctx.errors.length - 1]).toContain('核对发送结果失败')
    expect(postIntakeMock).toHaveBeenCalledTimes(1)
  })

  it('ignores duplicate retry clicks while a retry is in flight', async () => {
    const ctx = makeHooks()
    const controller = createIntakeSubmission(ctx.hooks)
    postIntakeMock.mockRejectedValueOnce(networkFailure())
    let releaseRead: (value: Session[]) => void = () => {}
    getIntakesMock.mockReturnValue(
      new Promise<Session[]>((resolve) => {
        releaseRead = resolve
      }),
    )
    await controller.send(createSend)
    const first = controller.retry()
    const second = await controller.retry()
    expect(second).toBe(false)
    postIntakeMock.mockResolvedValueOnce({
      data: serverSession({ messages: [{ id: 'i2', role: 'user', text: '修登录超时' }] }),
    })
    releaseRead([serverSession({})])
    expect(await first).toBe(true)
    expect(postIntakeMock).toHaveBeenCalledTimes(2)
  })

  it('rejects a fresh send while a submission is pending', async () => {
    const ctx = makeHooks()
    const controller = createIntakeSubmission(ctx.hooks)
    postIntakeMock.mockRejectedValueOnce(networkFailure())
    await controller.send(createSend)
    expect(await controller.send({ ...createSend, repo: 'acme/other' })).toBe(false)
    expect(ctx.errors[ctx.errors.length - 1]).toContain('pending')
    expect(postIntakeMock).toHaveBeenCalledTimes(1)
  })

  it('does not clear the draft when the retry fails', async () => {
    const ctx = makeHooks()
    const controller = createIntakeSubmission(ctx.hooks)
    postIntakeMock.mockRejectedValue(networkFailure())
    getIntakesMock.mockResolvedValue([serverSession({})])
    await controller.send(createSend)
    expect(await controller.retry()).toBe(false)
    expect(ctx.clearedDrafts).toHaveLength(0)
    expect(controller.pending).toBe(true)
  })

  it('gives an actionable refresh hint on a 409 conflict and clears pending', async () => {
    const ctx = makeHooks()
    const controller = createIntakeSubmission(ctx.hooks)
    postInputMock.mockRejectedValueOnce({ kind: 'server', status: 409, message: 'conflict' })
    expect(await controller.send(sessionSend)).toBe(false)
    expect(ctx.errors[ctx.errors.length - 1]).toContain('刷新')
    expect(controller.pending).toBe(false)
    expect(ctx.conflicts).toHaveLength(1)
    expect(ctx.clearedDrafts).toHaveLength(0)
  })

  it('keeps the submission pending on a malformed success payload so it can be verified', async () => {
    const ctx = makeHooks()
    const controller = createIntakeSubmission(ctx.hooks)
    postIntakeMock.mockResolvedValueOnce({ data: {} })
    expect(await controller.send(createSend)).toBe(false)
    expect(controller.pending).toBe(true)
    expect(ctx.errors[ctx.errors.length - 1]).toContain('malformed')
    expect(ctx.clearedDrafts).toHaveLength(0)
  })
})

describe('intake submission bridge stability', () => {
  beforeEach(() => {
    getIntakesMock.mockReset()
    postIntakeMock.mockReset()
  })

  function makeBridge() {
    let mounted = true
    let userId: string | null = 'u1'
    const saved: Array<[Session, Input]> = []
    const errors: Array<string | null> = []
    const bridge = createIntakeSubmissionBridge({
      setBusy: () => {},
      setPending: () => {},
      setError: (error) => errors.push(error),
      clearSentDraft: () => {},
      currentUserId: () => userId,
      isMounted: () => mounted,
    })
    return {
      bridge,
      errors,
      saved,
      sync: () =>
        bridge.sync(
          (session, input) => saved.push([session, input]),
          () => {},
        ),
      unmount: () => {
        mounted = false
      },
      switchUser: () => {
        userId = 'u2'
      },
    }
  }

  it('keeps the same controller and its pending send across sync calls with fresh callbacks', async () => {
    const ctx = makeBridge()
    ctx.sync()
    const first = ctx.bridge.controller
    ctx.sync()
    expect(ctx.bridge.controller).toBe(first)
    postIntakeMock.mockRejectedValueOnce(networkFailure())
    expect(await first.send(createSend)).toBe(false)
    ctx.sync()
    expect(first.pending).toBe(true)
  })

  it('delivers onSaved through the latest synced callback', async () => {
    const ctx = makeBridge()
    ctx.sync()
    postIntakeMock.mockResolvedValueOnce({
      data: serverSession({ messages: [{ id: 'i2', role: 'user', text: '修登录超时' }] }),
    })
    expect(await ctx.bridge.controller.send(createSend)).toBe(true)
    expect(ctx.saved.map(([, input]) => input.id)).toEqual(['i2'])
  })

  it('does not replay after unmount and keeps the pending send for the next verification', async () => {
    const ctx = makeBridge()
    ctx.sync()
    postIntakeMock.mockRejectedValueOnce(networkFailure())
    await ctx.bridge.controller.send(createSend)
    ctx.unmount()
    getIntakesMock.mockResolvedValue([serverSession({})])
    expect(await ctx.bridge.controller.retry()).toBe(false)
    expect(postIntakeMock).toHaveBeenCalledTimes(1)
  })

  it('does not replay after the user changed mid-submission', async () => {
    const ctx = makeBridge()
    ctx.sync()
    postIntakeMock.mockRejectedValueOnce(networkFailure())
    await ctx.bridge.controller.send(createSend)
    ctx.switchUser()
    getIntakesMock.mockResolvedValue([serverSession({})])
    expect(await ctx.bridge.controller.retry()).toBe(false)
    expect(postIntakeMock).toHaveBeenCalledTimes(1)
  })
})
