import type { StorageResponse } from '../../api/types'

const gib = 1024 ** 3
const at = '2025-06-02T10:00:00+08:00'
const scope = { source: 'server', project: 'demo', issue: '643' }
const other = { source: 'server', project: 'other', issue: '9' }
const growth = {
  days_7: { measured_days: 6, bytes_per_day: -1536.25 },
  days_30: { measured_days: 28, bytes_per_day: 2 * gib + 0.5 },
}
const cleanup = {
  scope: 'server_artifact', project: 'demo', issue: '643', batch: 'cleanup-demo', at,
  entries: [
    { scope: 'server_artifact', owner: 'demo#643', target: 'expired-copy', reason: 'temporary_expired',
      reclaimable: true, eligible_at: at, estimated_bytes: 576, estimated_allocated_bytes: 4096 },
    { scope: 'server_artifact', owner: 'demo#643', target: 'only-original', reason: 'pinned',
      estimated_bytes: 2048 },
  ],
  estimated_bytes: 576, estimated_allocated_bytes: 4096,
} satisfies NonNullable<StorageResponse['retention']>['batches'][number]
const executedCopy = {
  scope: 'server_artifact', owner: 'demo#643', target: 'expired-copy', reason: 'temporary_expired',
  eligible_at: at, estimated_bytes: 576, estimated_allocated_bytes: 4096,
}

export const detailedStorage: Partial<StorageResponse> = {
  inventory: {
    at, stale: true, truncated: true,
    groups: [
      { scope: { source: 'server', project: 'demo' }, kind: 'issue_archive', allocated_bytes: gib, growth },
      { scope: { source: 'server', project: 'other' }, kind: 'cache', allocated_bytes: null },
      { scope: { source: 'server', project: 'demo' }, kind: 'temporary_copy', allocated_bytes: 4096 },
    ],
    entries: [
      { scope, kind: 'issue_archive', retention: 'permanent', reason: 'archived_issue_evidence',
        logical_bytes: 1024, stored_bytes: 576, allocated_bytes: 4096, pending_supplement: 0 },
      { scope, kind: 'temporary_copy', retention: 'expiring', reason: 'rolling_storage_samples',
        logical_bytes: null, stored_bytes: 256, allocated_bytes: 4096, expires_at: at },
      { scope, kind: 'temporary_copy', retention: 'unknown', reason: 'managed_staging',
        logical_bytes: null, stored_bytes: 128, allocated_bytes: 0 },
      { scope: other, kind: 'cache', retention: 'rebuildable', reason: '',
        logical_bytes: null, stored_bytes: 0, allocated_bytes: null },
    ],
  },
  log_budget: {
    limit_bytes: 100 * gib, warning_pct: 80, warning_days: 30, allocated_bytes: null,
    growth: { ...growth, days_30: { measured_days: 1, bytes_per_day: null } },
  },
  alerts: [{ kind: 'disk', label: '磁盘读数 95%', detail: '示例压力', scope }],
  failures: [
    { kind: 'disk_pressure', scope, at, reason: '磁盘读数 95%', pending_supplement: 2 },
    { kind: 'inode_pressure', scope, at, reason: 'inode 读数 99%' },
    { kind: 'permission_denied', scope, at, reason: '无权读取归档', safe_action: '核查采集权限' },
    { kind: 'collection_stale', scope, at, reason: '快照超时' },
    { kind: 'write_failed', scope, at, reason: '归档写入受阻' },
    { kind: 'reclaim_failed', scope, at, reason: '目录不可写' },
  ],
  history: {
    truncated: true,
    events: [
      { id: 'fault', at, scope, kind: 'process_fault', outcome: 'failed' },
      { id: 'version', at, scope, kind: 'version_change', version: 'v1.2.3' },
      { id: 'config', at, scope, kind: 'config_change', detail: '增大采集间隔' },
      { id: 'gap', at, scope, kind: 'archive_gap', outcome: 'pending' },
      { id: 'supplement', at, scope, kind: 'supplement', outcome: 'completed' },
      { id: 'recovery', at, scope, kind: 'recovery', outcome: 'completed' },
      { id: 'interrupted', at, scope, kind: 'reclaim', outcome: 'interrupted', cleanup_batch: cleanup.batch },
      { id: 'long-term', at, scope, kind: 'reclaim', outcome: 'completed',
        cleanup_batch: 'retained-fact', detail: '已核实物理释放 4096 字节' },
      { id: 'other', at, scope: other, kind: 'recovery', detail: '其他项目历史' },
    ],
  },
  retention: {
    at,
    batches: [cleanup, { ...cleanup, batch: 'cleanup-other', project: 'other', issue: '9' }],
    runs: [
      { ...cleanup, state: 'failed', failure: '目录不可写', released_allocated_bytes: 0,
        entries: [{ ...executedCopy, failure: '权限不足', released_allocated_bytes: 0 }] },
      { ...cleanup, batch: 'old-record', state: 'completed', released_bytes: 512,
        entries: [{ ...executedCopy, released_bytes: 512 }] },
      { ...cleanup, batch: 'verified', state: 'reconciled', reconciled: true, released_allocated_bytes: 8192,
        entries: [{ ...executedCopy, released_bytes: 576, released_allocated_bytes: 8192 }] },
      { ...cleanup, batch: 'shared-copy', state: 'completed', released_bytes: 576, released_allocated_bytes: 0,
        entries: [{ ...executedCopy, target: 'shared-copy', released_bytes: 576, released_allocated_bytes: 0 }] },
    ],
  },
}
