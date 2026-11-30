import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import { DaemonWatcher, type DaemonSnapshot, type EventSourceLike } from '../src/client/daemon-client.ts'

describe('daemon watcher resync + cleanup', () => {
  it('reopens resynced nodes from a fresh snapshot cursor and aborts an in-flight refresh on dispose', async () => {
    interface FakeSource extends EventSourceLike {
      closed: boolean
      emit(type: string): void
    }
    const sources: FakeSource[] = []
    const signals: AbortSignal[] = []
    const cursors: string[] = []
    let snapshotCall = 0
    const snapshots: DaemonSnapshot[] = [
      {
        nodes: [{ node_id: 'n1', name: 'n1', ok: true, stream_cursor: '1' }],
        stream_cursors: { n1: '1' },
        generated_at: '',
      },
      {
        nodes: [{ node_id: 'n1', name: 'n1', ok: true, stream_cursor: '7' }],
        stream_cursors: { n1: '7' },
        generated_at: '',
      },
    ]
    const updates: DaemonSnapshot[] = []
    const watcher = new DaemonWatcher({
      fetchSnapshot: (signal) => {
        signals.push(signal)
        snapshotCall += 1
        if (snapshotCall <= 2) return Promise.resolve(snapshots[snapshotCall - 1])
        return new Promise<DaemonSnapshot>(() => {}) // third refresh stays in flight until dispose
      },
      createEventSource: (_nodeId, cursor) => {
        cursors.push(cursor)
        const listeners = new Map<string, (ev: MessageEvent) => void>()
        const source: FakeSource = {
          addEventListener(type, listener) {
            listeners.set(type, listener)
          },
          close() {
            source.closed = true
          },
          closed: false,
          emit(type) {
            listeners.get(type)?.({ data: '{}' } as MessageEvent)
          },
        }
        sources.push(source)
        return source
      },
      offlineReprobeMs: 3_600_000,
      refreshDebounceMs: 1,
      onUpdate: (snap) => updates.push(snap),
    })
    const wait = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms))
    await wait(20)
    assert.equal(cursors.length, 1)
    assert.equal(cursors[0], '1')

    // Resync closes the stream and schedules a fresh snapshot read.
    sources[0].emit('resync')
    await wait(20)
    assert.ok(sources[0].closed, 'resynced stream must be closed')
    assert.equal(cursors.length, 2)
    assert.equal(cursors[1], '7', 'resynced node must reopen at the fresh stream_cursor')
    assert.equal(updates.length, 2)

    // Start a third refresh that never resolves, then dispose.
    sources[1].emit('task.updated')
    await wait(20)
    assert.equal(snapshotCall, 3)
    assert.equal(signals.length, 3)

    watcher.dispose()
    assert.ok(
      sources.every((s) => s.closed),
      'dispose closes every stream',
    )
    assert.ok(signals[2].aborted, 'in-flight snapshot fetch must be aborted on dispose')
    assert.ok(!signals[1].aborted, 'already-completed refresh signal stays untouched')
  })
})
