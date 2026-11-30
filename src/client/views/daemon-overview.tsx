import React from 'react'
import {
  getLegacyState,
  getStoreState,
  loadLegacyDetail,
  subscribeLegacy,
  subscribeStore,
  refreshBoardAfterMutation,
  type DaemonStoreState,
} from '../daemon-store.ts'
import type { LegacyWishDetailData, LegacyWishSummary } from '../daemon-client.ts'
import { AnalyticsView } from './analytics-view.tsx'
import { BoardView } from './board-view.tsx'
import { NodeSettingsView } from './node-settings-view.tsx'
import { RepoConfigView } from './repo-config-view.tsx'
import { TaskProcessView } from './task-process-view.tsx'

type OverviewTab = 'board' | 'settings' | 'analytics'

function statusPillClass(status: string): string {
  if (status === 'running' || status === 'spec' || status === 'review') return 'cv-pill cv-pill-business'
  if (status === 'awaiting_reply' || status === 'blocked' || status === 'awaiting_decision')
    return 'cv-pill cv-pill-warn'
  if (status === 'failed' || status === 'cancelled') return 'cv-pill cv-pill-error'
  if (status === 'merged' || status === 'completed' || status === 'passed') return 'cv-pill cv-pill-success'
  return 'cv-pill cv-pill-muted'
}

function NodeRow(props: {
  nodeId: string
  name: string
  ok: boolean
  error?: string
  slots?: string
  incomplete?: boolean
}) {
  const { nodeId, name, ok, error, slots, incomplete } = props
  return (
    <div className="cv-task-item">
      <div className="cv-task-head">
        <span className="cv-task-title">{name}</span>
        <span className={ok ? 'cv-pill cv-pill-success' : 'cv-pill cv-pill-error'}>{ok ? '在线' : '离线'}</span>
      </div>
      <div className="cv-wish-meta">
        <span className="cv-mono">{nodeId}</span>
        {slots ? <span>{slots}</span> : null}
        {incomplete ? <span className="cv-pill cv-pill-warn">列表不完整</span> : null}
      </div>
      {!ok && error ? <div className="cv-hint">{error}（离线节点的任务按最后快照展示，安全写操作已禁用）</div> : null}
    </div>
  )
}

function LegacyItem(props: { wish: LegacyWishSummary }) {
  const { wish } = props
  const legacy = getLegacyState()
  const detail: LegacyWishDetailData | null = legacy.details[wish.wish_id] ?? null
  const error = legacy.detailErrors[wish.wish_id]
  const loading = legacy.loadingDetail[wish.wish_id]
  return (
    <details
      className="cv-details"
      onToggle={(ev) => ((ev.target as HTMLDetailsElement).open ? loadLegacyDetail(wish.wish_id) : undefined)}
    >
      <summary>
        {wish.title || wish.wish_id}
        {wish.potentially_in_flight ? <span className="cv-pill cv-pill-warn">可能在途</span> : null}
        {wish.integrity_warning ? <span className="cv-pill cv-pill-error">记录异常</span> : null}
      </summary>
      <div className="cv-wish-meta" style={{ marginTop: 6 }}>
        <span className="cv-pill cv-pill-muted">{wish.status}</span>
        {wish.github_ref ? <span className="cv-mono">{wish.github_ref}</span> : null}
        <span>{wish.updated_at.slice(0, 16).replace('T', ' ')}</span>
      </div>
      {error ? (
        <div className="cv-hint" style={{ color: 'var(--dsw-alias-state-error-primary)' }}>
          {error}
        </div>
      ) : null}
      {loading ? <div className="cv-hint">读取中…</div> : null}
      {detail ? (
        <div className="cv-task-list" style={{ marginTop: 6 }}>
          {detail.runs.map((run) => (
            <div key={run.id} className="cv-task-item">
              <div className="cv-task-head">
                <span className="cv-task-title">{run.stage}</span>
                <span className={statusPillClass(run.status)}>{run.status}</span>
              </div>
              <div className="cv-wish-meta">
                <span>{run.started_at.slice(0, 16).replace('T', ' ')}</span>
                {run.finished_at ? <span>→ {run.finished_at.slice(11, 16)}</span> : null}
              </div>
            </div>
          ))}
          {detail.events.length > 0 ? (
            <div className="cv-hint">
              共 {detail.events.length} 条事件；最近：
              {detail.events
                .slice(-3)
                .map((e) => e.type)
                .join('、')}
            </div>
          ) : null}
        </div>
      ) : null}
    </details>
  )
}

function useDaemonStore(): DaemonStoreState {
  return React.useSyncExternalStore(subscribeStore, getStoreState, getStoreState)
}

function useLegacy(): ReturnType<typeof getLegacyState> {
  return React.useSyncExternalStore(subscribeLegacy, getLegacyState, getLegacyState)
}

/**
 * Daemon panel: global kanban (#194) + read-only historical / node sections
 * retained from #193. Selecting a task keeps only its global id; the fresh
 * task is derived from the store after each authoritative snapshot.
 */
export function DaemonOverview(props: { onClose: () => void }) {
  const store = useDaemonStore()
  const legacy = useLegacy()
  const [selectedTaskId, setSelectedTaskId] = React.useState<string | null>(null)
  const [legacySectionOpen, setLegacySectionOpen] = React.useState(false)
  const [tab, setTab] = React.useState<OverviewTab>('board')

  const noNodesConfigured = store.snapshot !== null && store.snapshot.nodes.length === 0
  const nodes = store.snapshot?.nodes ?? []
  const hasNodes = nodes.length > 0
  const onlineTasks = store.tasks
  const selectedTask = selectedTaskId ? store.tasks.find((t) => t.global_task_id === selectedTaskId) : undefined

  return (
    <aside className="cv-panel" aria-label="ClickVibe Daemon 总览">
      <header className="cv-header">
        <div className="cv-header-left">
          <span className="cv-brand">ClickVibe</span>
          <span className="cv-pill cv-pill-review">Daemon 总览</span>
          {store.attentionCount.total > 0 ? (
            <span className="cv-pill cv-pill-warn">{store.attentionCount.total} 需要我</span>
          ) : null}
        </div>
        <div className="cv-header-actions">
          <button
            type="button"
            className="cv-icon-btn"
            data-active={tab === 'settings' ? 'true' : 'false'}
            aria-pressed={tab === 'settings'}
            title="节点与 Repo 配置"
            onClick={() => setTab(tab === 'settings' ? 'board' : 'settings')}
          >
            设置
          </button>
          <button
            type="button"
            className="cv-icon-btn"
            data-active={tab === 'analytics' ? 'true' : 'false'}
            aria-pressed={tab === 'analytics'}
            title="统计看板"
            onClick={() => setTab(tab === 'analytics' ? 'board' : 'analytics')}
          >
            统计
          </button>
          <button type="button" className="cv-icon-btn" title="关闭面板" onClick={props.onClose}>
            ✕
          </button>
        </div>
      </header>

      {store.streamError ? (
        <div className="cv-banner cv-banner-error" role="alert">
          <span>{store.streamError}</span>
        </div>
      ) : null}

      <div className="cv-body">
        {tab === 'settings' ? (
          <>
            <NodeSettingsView />
            <section aria-label="Repo 模型配置">
              <RepoConfigView nodes={nodes} />
            </section>
          </>
        ) : tab === 'analytics' ? (
          <AnalyticsView nodes={nodes} />
        ) : selectedTaskId ? (
          <TaskProcessView
            selectedTaskId={selectedTaskId}
            freshTask={selectedTask}
            stale={selectedTask ? store.staleTaskIds.has(selectedTask.global_task_id) : false}
            online={selectedTask ? store.onlineTaskIds.has(selectedTask.global_task_id) : false}
            wave={store.wave.activity}
            onBack={() => setSelectedTaskId(null)}
            onAccepted={refreshBoardAfterMutation}
          />
        ) : (
          <>
            {store.loading ? <div className="cv-hint">正在读取节点快照…</div> : null}

            {noNodesConfigured ? (
              <div className="cv-empty">
                <span className="cv-empty-title">尚未配置 Daemon 节点</span>
                <span className="cv-empty-desc">
                  可通过上方「设置」登记节点（id / base_url / token），并确保各节点唯一声明其托管的 Repo。
                  归属冲突或节点离线时，写操作会被明确拒绝而不会重复执行。
                </span>
              </div>
            ) : null}

            {hasNodes ? (
              <section aria-label="全局看板">
                <div className="cv-group-head">
                  <span>全局看板</span>
                  <span>
                    {store.attentionCount.total > 0
                      ? `${store.attentionCount.total} 需要我（任务 ${store.attentionCount.tasks} + 收集 ${store.attentionCount.intakes}）`
                      : `${onlineTasks.length} 个任务`}
                  </span>
                </div>
                <BoardView
                  board={store.board}
                  tasks={store.tasks}
                  attention={store.attention}
                  intakes={store.intakes}
                  attentionTotal={store.attentionCount.total}
                  staleIds={store.staleTaskIds}
                  onOpenTask={(task) => setSelectedTaskId(task.global_task_id)}
                />
              </section>
            ) : null}

            {hasNodes ? (
              <section aria-label="节点">
                <div className="cv-group-head">
                  <span>节点</span>
                  <span>
                    {nodes.filter((n) => n.ok).length}/{nodes.length} 在线
                  </span>
                </div>
                <div className="cv-group-list">
                  {nodes.map((node) => (
                    <NodeRow
                      key={node.node_id}
                      nodeId={node.node_id}
                      name={node.name ?? node.node_id}
                      ok={node.ok}
                      error={node.error}
                      incomplete={node.incomplete}
                      slots={
                        node.node_info?.slots
                          ? `槽位 ${node.node_info.slots.used}/${node.node_info.slots.capacity}`
                          : undefined
                      }
                    />
                  ))}
                </div>
              </section>
            ) : null}

            <section aria-label="历史记录">
              <details
                className="cv-details"
                open={legacySectionOpen}
                onToggle={(ev) => setLegacySectionOpen((ev.target as HTMLDetailsElement).open)}
              >
                <summary>
                  <span>旧版历史（只读）</span>
                  {legacy.wishes ? <span className="cv-hint">{legacy.wishes.length}</span> : null}
                </summary>
                {legacy.error ? (
                  <div className="cv-hint" style={{ color: 'var(--dsw-alias-state-error-primary)' }}>
                    {legacy.error}
                  </div>
                ) : null}
                {legacy.wishes && legacy.wishes.length === 0 ? <div className="cv-hint">没有旧版本地记录。</div> : null}
                <div className="cv-group-list">
                  {(legacy.wishes ?? []).map((wish) => (
                    <LegacyItem key={wish.wish_id} wish={wish} />
                  ))}
                </div>
              </details>
            </section>
          </>
        )}
      </div>
    </aside>
  )
}
