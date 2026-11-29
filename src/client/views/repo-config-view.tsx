import React from 'react'
import { DaemonApiError, type DaemonNodeSnapshot } from '../daemon-client.ts'
import {
  applyEditsToRaw,
  describeRole,
  editsFromRaw,
  type ConfigEdits,
  type FieldEdit,
  type RepoConfigGet,
  type RepoRole,
  REPO_ROLES,
} from '../repo-config.ts'
import { apiDaemonNodes, apiRepoConfigGet, apiRepoConfigPut } from '../settings-client.ts'

/**
 * #196 per-Repo role model configuration, bound to the exact selected
 * node+endpoint+repo (editor keyed by that triple; endpoint always read from
 * the CURRENT node snapshot). Saves fetch the LATEST raw overrides + ETag
 * from the same pinned read, apply only the user's difference, and PUT the
 * raw document itself with If-Match; on 412 the latest config is loaded and
 * the draft retained — no implicit overwrite.
 */

interface RepoConfigViewProps {
  nodes: DaemonNodeSnapshot[]
}

interface EditorTarget {
  nodeId: string
  repo: string
}

const THINK_OPTIONS = ['low', 'medium', 'high', 'xhigh']
const INHERIT = '__inherit__' // field-level inherit sentinel inside selects
const MODEL_BACKEND_DEFAULT = '' // explicit model:"" = backend default (a set value, not inherit)

function repoOptionsFor(node: DaemonNodeSnapshot, declared: string[]): string[] {
  const live = node.ok && node.node_info ? node.node_info.repos : []
  return [...new Set([...live, ...declared].map((r) => r.toLowerCase()))].sort()
}

export function RepoConfigView(props: RepoConfigViewProps) {
  const { nodes } = props
  const [declaredByNode, setDeclaredByNode] = React.useState<Record<string, string[]>>({})
  const [selectedNodeId, setSelectedNodeId] = React.useState('')
  const [repo, setRepo] = React.useState('')

  React.useEffect(() => {
    let cancelled = false
    void apiDaemonNodes()
      .then((entries) => {
        if (cancelled) return
        const map: Record<string, string[]> = {}
        for (const e of entries) map[e.id] = e.declarations_known ? e.declared_repos.map((r) => r.toLowerCase()) : []
        setDeclaredByNode(map)
      })
      .catch(() => undefined)
    return () => {
      cancelled = true
    }
  }, [])

  const selectedNode = selectedNodeId ? (nodes.find((n) => n.node_id === selectedNodeId) ?? null) : null
  const healthy = selectedNode ? selectedNode.ok && selectedNode.node_info?.healthy !== false : false
  const repos = selectedNode ? repoOptionsFor(selectedNode, declaredByNode[selectedNode.node_id] ?? []) : []

  if (nodes.length === 0) {
    return (
      <div className="cv-empty">
        <span className="cv-empty-title">Repo 模型配置</span>
        <span className="cv-empty-desc">尚未配置 Daemon 节点：先在上方「节点管理」登记节点。</span>
      </div>
    )
  }

  return (
    <>
      <div className="cv-group-head">
        <span>按 Repo 配置角色模型</span>
        <span>{selectedNode && !healthy ? '节点不可用：不读取也不写入' : ''}</span>
      </div>

      <div className="cv-task-list">
        <label className="cv-wish-meta">
          节点
          <select
            className="cv-select"
            value={selectedNodeId}
            onChange={(ev) => {
              setSelectedNodeId(ev.target.value)
              setRepo('')
            }}
          >
            <option value="">选择节点…</option>
            {nodes.map((n) => (
              <option key={n.node_id} value={n.node_id}>
                {n.name ?? n.node_id}
                {n.ok && n.node_info?.healthy !== false ? '' : '（不可用）'}
              </option>
            ))}
          </select>
        </label>
        <label className="cv-wish-meta">
          Repo
          <select
            className="cv-select"
            value={repo}
            disabled={!selectedNode}
            onChange={(ev) => setRepo(ev.target.value)}
          >
            <option value="">选择 Repo…</option>
            {repos.map((r) => (
              <option key={r} value={r}>
                {r}
              </option>
            ))}
          </select>
        </label>
      </div>

      {selectedNode && healthy && repo ? (
        <RepoConfigEditor
          key={`${selectedNode.node_id}|${selectedNode.endpoint ?? ''}|${repo}`}
          target={{ nodeId: selectedNode.node_id, repo }}
          node={selectedNode}
        />
      ) : null}
    </>
  )
}

interface EditorProps {
  target: EditorTarget
  node: DaemonNodeSnapshot
}

function FieldSelect(props: {
  ariaLabel: string
  edit: FieldEdit
  options: Array<{ value: string; label: string }>
  onChange: (next: FieldEdit) => void
}) {
  const { ariaLabel, edit, options, onChange } = props
  return (
    <label className="cv-wish-meta">
      {ariaLabel}
      {/* One native select per role+field with an explicit inherit sentinel;
          no mode toggles that reveal different controls. */}
      <select
        className="cv-select"
        aria-label={ariaLabel}
        value={edit.mode === 'set' ? edit.value : INHERIT}
        onChange={(ev) =>
          onChange(
            ev.target.value === INHERIT ? { mode: 'inherit', value: '' } : { mode: 'set', value: ev.target.value },
          )
        }
      >
        <option value={INHERIT}>继承（清除该字段覆盖）</option>
        {options.map((o) => (
          <option key={o.value} value={o.value}>
            {o.label}
          </option>
        ))}
        {edit.mode === 'set' && edit.value !== '' && !options.some((o) => o.value === edit.value) ? (
          <option value={edit.value}>{edit.value}（当前值）</option>
        ) : null}
      </select>
    </label>
  )
}

/** Keyed by exact node+endpoint+repo: state resets on any target change. */
function RepoConfigEditor(props: EditorProps) {
  const { target, node } = props
  const [config, setConfig] = React.useState<RepoConfigGet | null>(null)
  const [etag, setEtag] = React.useState<string | undefined>(undefined)
  const [edits, setEdits] = React.useState<ConfigEdits | null>(null)
  const [initialEdits, setInitialEdits] = React.useState<ConfigEdits | null>(null)
  const [loading, setLoading] = React.useState(true)
  const [saving, setSaving] = React.useState(false)
  const [message, setMessage] = React.useState<string | null>(null)
  const [error, setError] = React.useState<string | null>(null)

  const expectedEndpoint = node.endpoint

  const applyLoaded = (loaded: RepoConfigGet, loadedTag: string | undefined) => {
    setConfig(loaded)
    setEtag(loadedTag)
    const fromRaw = editsFromRaw(loaded.overrides ?? {})
    setEdits(fromRaw)
    setInitialEdits(fromRaw)
  }

  /** Reload latest raw + ETag on the same pinned target; null on failure. */
  const loadLatest = React.useCallback(async (): Promise<{
    latest: RepoConfigGet
    latestTag: string | undefined
  } | null> => {
    try {
      const { config: data, etag: loadedTag } = await apiRepoConfigGet(target.repo, {
        expectedNode: target.nodeId,
        expectedEndpoint,
      })
      return { latest: data, latestTag: loadedTag }
    } catch {
      return null
    }
  }, [target.repo, target.nodeId, expectedEndpoint])

  React.useEffect(() => {
    let cancelled = false
    setLoading(true)
    void (async () => {
      const result = await loadLatest()
      if (cancelled) return
      if (result === null) setError('配置读取失败')
      else applyLoaded(result.latest, result.latestTag)
      setLoading(false)
    })()
    return () => {
      cancelled = true
    }
  }, [target.nodeId, expectedEndpoint, target.repo, loadLatest])

  const backends = (node.node_info?.backends ?? []).filter((b) => b.available)
  // Saving needs BOTH the raw overrides document and the ETag from the same
  // pinned read; old daemons without them stay readable but not writable.
  const canSave = etag !== undefined && config?.overrides !== undefined && edits !== null && initialEdits !== null

  async function handleSave(): Promise<void> {
    if (!edits || !initialEdits) return
    setSaving(true)
    setError(null)
    setMessage(null)
    try {
      // Latest raw + ETag from the SAME pinned read; the ETag is required.
      const fetched = await loadLatest()
      if (fetched === null) {
        setError('无法读取最新配置，未保存')
        return
      }
      const { latest, latestTag } = fetched
      if (latest.overrides === undefined) {
        setError('节点未返回原始覆盖文档，无法安全保存；请升级节点后再试')
        return
      }
      if (latestTag === undefined) {
        setError('节点未提供 ETag，无法安全保存；请升级节点后再试')
        return
      }
      const rawDoc = applyEditsToRaw(latest.overrides, edits, initialEdits)
      const { config: saved, etag: savedTag } = await apiRepoConfigPut(
        target.repo,
        { expectedNode: target.nodeId, expectedEndpoint },
        rawDoc as unknown as Record<string, unknown>,
        latestTag,
      )
      applyLoaded(saved, savedTag)
      setMessage('已保存并热生效')
    } catch (err) {
      if (err instanceof DaemonApiError && err.status === 412) {
        // Conflict: reload latest raw+ETag on the same target, rebase the
        // baseline from latest raw and REBASE the user draft onto it. Never
        // an implicit overwrite — the rebased draft is applied only via the
        // existing Save. If the refresh fails, the draft stays untouched.
        const fetched = await loadLatest()
        if (fetched !== null && fetched.latest.overrides !== undefined) {
          const baseline = editsFromRaw(fetched.latest.overrides)
          const rebasedDoc = applyEditsToRaw(fetched.latest.overrides, edits, initialEdits)
          setConfig(fetched.latest)
          setEtag(fetched.latestTag)
          setInitialEdits(baseline)
          setEdits(editsFromRaw(rebasedDoc))
          setError('配置已被其他会话修改（412）：已加载最新配置并保留你的修改作为草稿，请确认后再次保存')
        } else {
          setError('配置已被其他会话修改（412）：刷新最新配置失败，当前草稿未改动，请稍后重试')
        }
      } else {
        setError(err instanceof Error ? err.message : String(err))
      }
    } finally {
      setSaving(false)
    }
  }

  if (loading && !config) return <div className="cv-hint">读取生效配置…</div>
  if (!config || !edits || !initialEdits) {
    return (
      <div className="cv-hint" style={{ color: 'var(--dsw-alias-state-error-primary)' }} role="alert">
        {error ?? '配置读取失败'}
      </div>
    )
  }

  return (
    <>
      {message ? (
        <div className="cv-hint" role="status">
          {message}
        </div>
      ) : null}
      {error ? (
        <div className="cv-hint" style={{ color: 'var(--dsw-alias-state-error-primary)' }} role="alert">
          {error}
        </div>
      ) : null}
      {loading ? <div className="cv-hint">刷新中…</div> : null}
      {!canSave ? <div className="cv-hint">节点未提供原始覆盖文档（旧版本）：可查看生效值，暂不支持保存。</div> : null}

      <div className="cv-hint">
        生效 merge_policy：{String(config.merge_policy ?? '继承默认')}；并发槽位：
        {config.concurrency?.slots ?? '继承默认'}；auto_discovery：
        {config.auto_discovery ? (config.auto_discovery.enabled ? '开启' : '关闭') : '继承默认'}
      </div>

      <div className="cv-group-list">
        {REPO_ROLES.map((role) => {
          const effective = config.role_models?.[role] ?? null
          const edit = edits.roles[role]
          const effBackend = edit.backend.mode === 'set' && edit.backend.value ? edit.backend.value : effective?.backend
          const models = backends.find((b) => b.name === effBackend)?.models ?? []
          return (
            <div key={role} className="cv-task-item">
              <div className="cv-task-head">
                <span className="cv-task-title">{role}</span>
                <span className={effective?.source === 'repo' ? 'cv-pill cv-pill-review' : 'cv-pill cv-pill-muted'}>
                  生效：{describeRole(effective)}
                  {effective?.source ? `（${effective.source}）` : ''}
                </span>
                <button
                  type="button"
                  className="cv-option-btn"
                  onClick={() => setEdits({ ...edits, roles: { ...edits.roles, [role]: { ...edit, inherit: true } } })}
                >
                  清除该角色覆盖
                </button>
              </div>
              <div className="cv-wish-meta">
                <FieldSelect
                  ariaLabel={`${role} backend`}
                  edit={edit.backend}
                  onChange={(next) =>
                    setEdits({ ...edits, roles: { ...edits.roles, [role]: { ...edit, backend: next } } })
                  }
                  options={backends.map((b) => ({ value: b.name, label: b.name }))}
                />
                <FieldSelect
                  ariaLabel={`${role} 模型`}
                  edit={edit.model}
                  onChange={(next) =>
                    setEdits({ ...edits, roles: { ...edits.roles, [role]: { ...edit, model: next } } })
                  }
                  options={[
                    // Explicit empty string = backend default (a set value, distinct from inherit).
                    { value: MODEL_BACKEND_DEFAULT, label: '（backend 默认，显式空值）' },
                    ...models.map((m) => ({ value: m, label: m })),
                  ]}
                />
                <FieldSelect
                  ariaLabel={`${role} thinking`}
                  edit={edit.thinking}
                  onChange={(next) =>
                    setEdits({ ...edits, roles: { ...edits.roles, [role]: { ...edit, thinking: next } } })
                  }
                  options={THINK_OPTIONS.map((t) => ({ value: t, label: t }))}
                />
              </div>
            </div>
          )
        })}
      </div>

      <div className="cv-task-item">
        <div className="cv-task-head">
          <span className="cv-task-title">merge_policy</span>
          <span className="cv-pill cv-pill-muted">
            生效：{String(config.merge_policy ?? '继承默认')}
            {config.overrides?.merge_policy !== undefined ? '（repo 覆盖）' : ''}
          </span>
        </div>
        <FieldSelect
          ariaLabel="merge_policy"
          edit={
            edits.mergePolicy.mode === 'set'
              ? { mode: 'set', value: edits.mergePolicy.value }
              : { mode: 'inherit', value: '' }
          }
          onChange={(next) =>
            setEdits({
              ...edits,
              mergePolicy: next.mode === 'set' ? { mode: 'set', value: next.value } : { mode: 'inherit', value: '' },
            })
          }
          options={[
            { value: 'manual', label: 'manual' },
            { value: 'auto-if-green', label: 'auto-if-green' },
          ]}
        />
      </div>

      <div className="cv-header-actions">
        <button
          type="button"
          className="cv-pill"
          disabled={saving || loading || !canSave}
          onClick={() => void handleSave()}
        >
          {saving ? '保存中…' : '保存覆盖'}
        </button>
      </div>
    </>
  )
}
