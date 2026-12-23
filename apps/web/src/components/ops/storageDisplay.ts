import type { StorageScopeRef } from "../../api/types"

// Fixed safe reason phrases known from the Server/Runner; unknown reasons
// are shown as-is, never guessed.
const REASON_ZH: Record<string, string> = {
  missing: '目录不存在',
  'walk failed': '遍历失败',
  'statfs failed': '磁盘空间采集失败',
  'reclaim failed': '回收失败',
  'prune failed': 'Git 清理失败',
  'gc failed': 'Git gc 失败',
  'collection failed': '采集失败',
  'branch advanced': '分支已推进',
  'deploy blocked': '部署被阻止',
  'active lease: mutations deferred': '活跃租约：变更延后',
  pinned: '已显式 pin 长期保留',
  issue_active: '工单仍在执行',
  issue_not_terminal: '工单尚未结束',
  end_time_unknown: '工单结束时间未知',
  issue_event_evidence: '在线工单证据',
  archived_issue_evidence: '已归档的工单证据',
  online_copy_until_verified_archive: '保留在线副本，等待核实归档',
  staged_issue_archive: '工单归档写入中的副本',
  private_intake_evidence: '私有需求会话证据',
  private_intake_original: '私有需求会话原始附件',
  native_session_original: '原生会话原件',
  system_audit_evidence: '系统审计证据',
  audit_pending_supplement: '审计记录待补送',
  storage_history: '存储系统历史',
  runner_diagnostic_evidence: 'Runner 诊断证据',
  reclaim_evidence: '历史回收凭证',
  deployment_evidence: '部署变更留证',
  git_maintenance_evidence: 'Git 维护留证',
  artifact_retention_unconfirmed: '成果材料留存规则待确认',
  artifact_pending_supplement: '成果材料待补送',
  derived_log_index: '可从日志重建的索引',
  derived_session_export: '可重新生成的会话导出',
  managed_staging: '写入或处理中间数据',
  rolling_storage_samples: '滚动保存的存储采样',
  recovery_copy: '用于核对和恢复的副本',
  managed_project_checkout: '受管理的项目检出目录',
  local_runner_runtime: '本机 Runner 运行目录',
  runner_git_cache: '可重建的 Git 缓存',
  runner_go_build_cache: '可重建的 Go 构建缓存',
  user_original: '用户原件',
  formal_review: '正式评审材料',
  delivery_reference: '交付所引用的材料',
  human_decision: '人工决定的凭证',
  incident: '异常留证',
  protection_unreadable: '保护状态无法读取',
  unconfirmed_pending: '等待确认，暂予保留',
  unmanaged_legacy: '旧材料留存规则待确认',
  already_expired: '已按留存规则到期',
  artifact_missing: '成果材料缺失',
  artifact_corrupt: '成果材料损坏',
  candidate_formal_expired: '候选正式材料已到期',
  candidate_formal_retention: '候选正式材料仍在留存期',
  temporary_expired: '临时副本已到期',
  temporary_retention: '临时副本仍在留存期',
  snapshot_expired: '存储采样已到期',
  snapshot_retention: '存储采样仍在留存期',
  time_unknown: '时间未知',
  history_corrupt: '历史数据损坏',
  history_unreadable: '历史数据无法读取',
  history_rewrite_failed: '历史数据重写失败',
  history_verify_failed: '历史数据核实失败',
  history_restore_failed: '历史数据恢复失败',
  history_reconcile_failed: '历史数据复核失败',
  'ok': '',
}

export function reasonText(reason?: string): string {
  if (!reason || reason === 'ok') return ''
  const zh = REASON_ZH[reason]
  return zh ? `${zh}（${reason}）` : reason
}

export function retentionReasonLabel(reason?: string): string {
  return (reason && (REASON_ZH[reason] ?? reason)) || '未知'
}

export function fmtBytes(n: number | null | undefined): string {
  if (typeof n !== 'number' || !Number.isFinite(n) || n < 0 || n > Number.MAX_SAFE_INTEGER) return '未知'
  if (n > 0 && n < 0.1) return '<0.1 B'
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
  let v = n
  let i = 0
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024
    i++
  }
  return `${Math.round(v * 10) / 10} ${units[i]}`
}

export function fmtPct(v: number | null | undefined): string {
  if (typeof v !== 'number' || !isFinite(v) || v < 0) return '未知'
  return `${Math.round(v * 10) / 10}%`
}

export function fmtTime(iso: string | null | undefined): string {
  if (!iso || isNaN(new Date(iso).getTime())) return '未知'
  return new Date(iso).toLocaleString()
}

export function asArray<T>(v: T[] | null | undefined): T[] {
  return Array.isArray(v) ? v : []
}

export function scopeText(scope?: StorageScopeRef): string {
  if (!scope) return '范围未指定'
  const source = scope.source === 'server' ? 'Server 本机' : scope.source || '来源未知'
  const owner = [scope.project, scope.issue && `#${scope.issue}`].filter(Boolean).join(' ')
  return owner ? `${source} · ${owner}` : source
}

export function matchesScope(record: StorageScopeRef, filter?: StorageScopeRef): boolean {
  return !filter || ((!filter.source || filter.source === record.source)
    && (!filter.project || filter.project === record.project)
    && (!filter.issue || filter.issue === record.issue))
}

export function pendingText(count?: number): string {
  return typeof count === 'number' && Number.isSafeInteger(count) && count >= 0
    ? `待补送 ${count} 条`
    : '待补送未知'
}
