import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type {
  CleanupBatchView, RetentionView, StorageFailureView, StorageHistoryView, StorageScopeRef,
} from '../../api/types'
import { StorageCleanup, StorageFailures, StorageHistory, type StorageLocation } from './StorageActivity'

// StorageActivity tests (issue #850): the activity panels must follow the
// Server's actual record semantics — a reconciled execution record is an
// interrupted run, a live write-ahead "started" record has no result yet
// and must never be presented as an actual release, cross-source jumps
// stay within the event's own scope, missing fields degrade to named
// gaps, and the layout keeps wrapping behaviour for narrow screens.

const at = '2025-06-02T10:00:00+08:00'
const demo: StorageScopeRef = { source: 'server', project: 'demo', issue: '643' }
const runnerScope: StorageScopeRef = { source: 'runner-2', project: 'demo', issue: '643' }

function batch(patch: Partial<CleanupBatchView> = {}): CleanupBatchView {
  return {
    batch: 'cleanup-demo', scope: 'server_copy', at, project: 'demo', issue: '643',
    entries: [{
      scope: 'server_copy', owner: 'demo#643', target: 'expired-copy',
      reason: 'temporary_expired', reclaimable: true, eligible_at: at,
      estimated_bytes: 576, estimated_allocated_bytes: 4096,
    }],
    estimated_bytes: 576, estimated_allocated_bytes: 4096,
    ...patch,
  }
}

function historyWith(events: StorageHistoryView['events']): StorageHistoryView {
  return { events, truncated: false }
}

function renderHistory(events: StorageHistoryView['events'], runs: CleanupBatchView[],
  location: StorageLocation | null = null) {
  const onJump = vi.fn()
  const onClear = vi.fn()
  render(<StorageHistory history={historyWith(events)} runs={runs} id="hist"
    location={location} onClear={onClear} onJump={onJump} />)
  return {
    onJump,
    panel: screen.getByRole('region', { name: '系统与回收历史' }),
  }
}

afterEach(() => {
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

describe('StorageCleanup execution records follow server semantics', () => {
  it('shows a reconciled record as interrupted and verified, not still running', () => {
    render(<StorageCleanup retention={{ at, batches: [], runs: [batch({ state: 'started', reconciled: true })] }}
      id="runs" run location={null} onClear={() => {}} />)
    const card = screen.getByRole('article', { name: '清理执行批次 cleanup-demo' })
    expect(card).toHaveTextContent('已中断 · 已复核')
    expect(card).not.toHaveTextContent('已开始')
    // Reconciled means the actual disk state was checked, so the release
    // facts of the record stay on screen.
    expect(card).not.toHaveTextContent('执行中')
  })

  it('shows a started record with a failure as interrupted', () => {
    render(<StorageCleanup retention={{ at, batches: [], runs: [batch({ state: 'started', failure: 'reclaim failed' })] }}
      id="runs" run location={null} onClear={() => {}} />)
    expect(screen.getByRole('article', { name: '清理执行批次 cleanup-demo' }))
      .toHaveTextContent('已中断')
  })

  it('shows a reconciled state as verified without inventing the interrupted flag', () => {
    render(<StorageCleanup retention={{ at, batches: [], runs: [
      batch({ state: 'reconciled', released_allocated_bytes: 0 }),
    ] } } id="runs" run location={null} onClear={() => {}} />)
    const card = screen.getByRole('article', { name: '清理执行批次 cleanup-demo' })
    expect(card).toHaveTextContent('已复核')
    expect(card).not.toHaveTextContent('已中断')
    expect(card).toHaveTextContent('已核实释放实占 0 B')
  })

  it('records a completed execution with a failure as failed, matching the Server history', () => {
    render(<StorageCleanup retention={{ at, batches: [], runs: [
      batch({ state: 'completed', failure: 'reclaim failed' }),
    ] } } id="runs" run location={null} onClear={() => {}} />)
    const card = screen.getByRole('article', { name: '清理执行批次 cleanup-demo' })
    expect(card).toHaveTextContent('失败')
    expect(card).not.toHaveTextContent('已完成')
  })

  it('never presents a live write-ahead started record as an actual release', () => {
    render(<StorageCleanup retention={{ at, batches: [], runs: [batch({ state: 'started' })] }}
      id="runs" run location={null} onClear={() => {}} />)
    const card = screen.getByRole('article', { name: '清理执行批次 cleanup-demo' })
    // The Server's own history records no reclaim event for a live
    // started batch: its result does not exist yet.
    expect(card).toHaveTextContent('执行中')
    expect(card).not.toHaveTextContent(/实际释放|已核实释放/)
    // The write-ahead plan itself stays readable, labelled as estimates.
    expect(card).toHaveTextContent('预计回收内容 576 B')
    expect(card).toHaveTextContent('预计释放实占 4 KiB')
  })

  it('keeps actual release facts on concluded records, unknown when unverified', () => {
    render(<StorageCleanup retention={{ at, batches: [], runs: [
      batch({ state: 'completed', released_bytes: 512 }),
      batch({ batch: 'verified', scope: 'server_copy', at,
        entries: [], estimated_bytes: 0, state: 'completed', released_allocated_bytes: 8192 }),
    ] } } id="runs" run location={null} onClear={() => {}} />)
    const unverified = screen.getByRole('article', { name: '清理执行批次 cleanup-demo' })
    expect(unverified).toHaveTextContent('实际释放内容 512 B')
    // released_allocated_bytes absent ⇒ the physical release was never
    // verified; it is shown as unknown, never as released or as zero.
    expect(unverified).toHaveTextContent('已核实释放实占 未知')
    expect(unverified).not.toHaveTextContent('已核实释放实占 0 B')
    expect(screen.getByRole('article', { name: '清理执行批次 verified' }))
      .toHaveTextContent('已核实释放实占 8 KiB')
  })

  it('renders two same-scope preview batches without a key collision', () => {
    // The server copy sweep can record two preview batches for the same
    // ownership scope; React would collapse them under a duplicate key.
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {})
    render(<StorageCleanup retention={{ at, batches: [batch(), batch()] , runs: [] }}
      id="preview" location={null} onClear={() => {}} />)
    expect(screen.getAllByRole('article', { name: '清理预览批次 cleanup-demo' })).toHaveLength(2)
    expect(consoleError).not.toHaveBeenCalled()
  })
})

describe('StorageActivity cross-source jumps and locations', () => {
  it('jumps to a run batch within the event scope and filters to that batch', async () => {
    const runs = [batch(), batch({ batch: 'cleanup-other', project: 'other', issue: '9' })]
    const { onJump } = renderHistory(
      [{ id: 'e1', at, scope: demo, kind: 'reclaim', cleanup_batch: 'cleanup-demo' }], runs)
    const user = userEvent.setup()
    await user.click(within(screen.getByRole('region', { name: '系统与回收历史' }))
      .getByRole('button', { name: '查看执行批次 cleanup-demo' }))
    expect(onJump).toHaveBeenCalledWith({ section: 'runs', scope: demo, batch: 'cleanup-demo' })
  })

  it('does not jump across sources that share an issue number or batch id', () => {
    // A runner-sourced event carrying the same batch id as a Server run
    // must not pull in the Server's execution record.
    const { panel } = renderHistory(
      [{ id: 'r1', at, scope: runnerScope, kind: 'reclaim', cleanup_batch: 'cleanup-demo' }],
      [batch()])
    expect(within(panel).queryByRole('button', { name: '查看执行批次 cleanup-demo' })).toBeNull()
    expect(panel).toHaveTextContent('批次 cleanup-demo · 执行明细未随本次接口返回')
    // The runner scope is still readable with its own source label.
    expect(panel).toHaveTextContent('runner-2 · demo #643')
  })

  it('does not jump to another project sharing the same issue number and batch id', () => {
    const { panel } = renderHistory(
      [{ id: 'r2', at, scope: { source: 'server', project: 'other', issue: '643' },
        kind: 'reclaim', cleanup_batch: 'cleanup-demo' }],
      [batch()])
    expect(within(panel).queryByRole('button', { name: '查看执行批次 cleanup-demo' })).toBeNull()
    expect(panel).toHaveTextContent('批次 cleanup-demo · 执行明细未随本次接口返回')
  })

  it('does not jump when the history event scope is incomplete', () => {
    const { panel } = renderHistory(
      [{ id: 'r3', at, scope: { source: 'server' }, kind: 'reclaim',
        cleanup_batch: 'cleanup-demo' }],
      [batch()])
    expect(within(panel).queryByRole('button', { name: '查看执行批次 cleanup-demo' })).toBeNull()
  })

  it('does not offer Server preview batches for a Runner-scoped location', () => {
    render(<StorageCleanup retention={{ at, batches: [batch()], runs: [] }} id="preview"
      location={{ section: 'preview', scope: runnerScope }} onClear={() => {}} />)
    const panel = screen.getByRole('region', { name: '清理预览' })
    expect(within(panel).queryByRole('article')).toBeNull()
    expect(panel).toHaveTextContent('当前范围暂无返回的清理预览')
  })

  it('filters located history to the current scope without crashing on records without a scope', () => {
    // A history record missing its scope must not crash the scope filter;
    // it is simply not attributable to a located scope.
    const { panel } = renderHistory([
      { id: 'a', at, scope: demo, kind: 'recovery', detail: '本项目' },
      { id: 'b', at, scope: { source: 'server', project: 'other', issue: '9' },
        kind: 'recovery', detail: '其他项目历史' },
      { id: 'c', at, kind: 'recovery', detail: '缺范围' } as unknown as StorageHistoryView['events'][number],
    ], [], { section: 'history', scope: demo })
    expect(panel).toHaveTextContent('本项目')
    expect(panel).not.toHaveTextContent('其他项目历史')
    expect(panel).not.toHaveTextContent('缺范围')
    expect(panel).toHaveTextContent('定位范围：Server 本机 · demo #643')
  })

  it('keeps the jump actions wrapping on narrow screens', () => {
    const failure: StorageFailureView = {
      at, scope: demo, kind: 'reclaim_failed', reason: '目录不可写',
    }
    const { container } = render(<StorageFailures failures={[failure]} onJump={() => {}} />)
    const links = container.querySelector('.flex-wrap')
    expect(links).not.toBeNull()
    // Every jump action stays inside a wrapping container so narrow
    // screens keep both actions reachable instead of clipping them.
    expect(within(screen.getByRole('region', { name: '当前异常与安全处置' }))
      .getAllByRole('button').map((b) => b.textContent))
      .toEqual(['查看清理预览', '查看系统历史'])
  })
})

describe('StorageActivity missing fields degrade to named gaps', () => {
  it('names a failure record whose kind is missing instead of rendering a blank alert', () => {
    render(<StorageFailures failures={[{ at, scope: demo, kind: undefined,
      reason: 'x' } as unknown as StorageFailureView]} onJump={() => {}} />)
    expect(screen.getByRole('alert')).toHaveTextContent('异常类型未知 · Server 本机 · demo #643')
  })

  it('names a history event whose kind is missing', () => {
    const { panel } = renderHistory(
      [{ id: 'x', at, scope: demo, kind: undefined } as unknown as StorageHistoryView['events'][number]], [])
    expect(panel).toHaveTextContent('未知事件')
  })

  it('shows an execution batch without a state as 状态未知 without release facts', () => {
    // A run record missing its state field cannot be concluded, so no
    // release line is shown for it either.
    render(<StorageCleanup retention={{ at, batches: [], runs: [batch({ state: undefined })] }}
      id="runs" run location={null} onClear={() => {}} />)
    const card = screen.getByRole('article', { name: '清理执行批次 cleanup-demo' })
    expect(card).toHaveTextContent('状态未知')
    expect(card).toHaveTextContent('执行结果尚未确认')
    expect(card).not.toHaveTextContent(/实际释放|已核实释放/)
  })

  it('names a missing batch id and entry target instead of rendering blanks', () => {
    render(<StorageCleanup retention={{ at, batches: [], runs: [batch({
      batch: undefined, state: 'completed',
      entries: [{ scope: 'server_copy', owner: 'demo#643', target: '', reason: '', estimated_bytes: 1 }],
    })] } } id="runs" run location={null} onClear={() => {}} />)
    const card = screen.getByRole('article', { name: '清理执行批次 批次号未知' })
    expect(card).toHaveTextContent('批次 批次号未知')
    expect(card).toHaveTextContent('目标未记录')
    expect(card).toHaveTextContent('未知')
  })

  it('treats missing history events and cleanup lists as unknown, never as released', () => {
    render(<StorageHistory history={{ truncated: false } as StorageHistoryView} runs={[]} id="hist"
      location={null} onClear={() => {}} onJump={() => {}} />)
    const history = screen.getByRole('region', { name: '系统与回收历史' })
    expect(history).toHaveTextContent('历史事件列表缺失')
    expect(history).not.toHaveTextContent(/实际释放|已核实释放/)

    render(<StorageCleanup retention={{ at } as unknown as RetentionView}
      id="runs" run location={null} onClear={() => {}} />)
    const cleanup = screen.getByRole('region', { name: '清理执行记录' })
    expect(cleanup).toHaveTextContent('清理执行记录列表缺失')
    expect(cleanup).not.toHaveTextContent(/实际释放|已核实释放/)
  })

  it('states that a history read failure is not a confirmed release', () => {
    render(<StorageFailures failures={[{ at, scope: { source: 'server' },
      kind: 'history_unavailable', reason: '部分存储历史无法读取' }]} onJump={() => {}} />)
    const panel = screen.getByRole('region', { name: '当前异常与安全处置' })
    expect(panel).toHaveTextContent('历史读取失败')
    expect(panel).toHaveTextContent('不能认定相关占用已经释放')
    expect(panel).not.toHaveTextContent(/实际释放|已核实释放/)
  })
})
