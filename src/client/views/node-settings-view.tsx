import React from 'react'
import { resetNodeAfterMutation } from '../daemon-store.ts'
import {
  apiDaemonNodeAction,
  apiDaemonNodes,
  type DaemonNodeEntry,
  type DaemonNodeTestResult,
} from '../settings-client.ts'

/**
 * #196 node manager: add / edit / remove / connectivity test over the
 * same-origin registry route. Tokens are write-only in the UI too: the edit
 * form never shows or prefills a stored token (blank = keep, explicit clear
 * checkbox = remove), and the server only ever answers with `has_token`.
 */

interface NodeSettingsViewProps {
  onNodesChanged?: () => void
}

interface DraftNode {
  id: string
  name: string
  base_url: string
  declared_repos: string
  declare: boolean
  token: string
  clearToken: boolean
}

function emptyDraft(): DraftNode {
  return { id: '', name: '', base_url: '', declared_repos: '', declare: false, token: '', clearToken: false }
}

function testResultLine(result: DaemonNodeTestResult | null): string {
  if (!result) return ''
  if (result.online)
    return `在线${result.healthy ? '' : '（不健康）'}；托管 Repo：${result.repos.join('、') || '（无）'}`
  return `连接失败：${result.error}`
}

export function NodeSettingsView(props: NodeSettingsViewProps) {
  const [nodes, setNodes] = React.useState<DaemonNodeEntry[]>([])
  const [loading, setLoading] = React.useState(true)
  const [message, setMessage] = React.useState<string | null>(null)
  const [error, setError] = React.useState<string | null>(null)
  const [draft, setDraft] = React.useState<DraftNode | null>(null)
  const [editingId, setEditingId] = React.useState<string | null>(null)
  const [testing, setTesting] = React.useState<Record<string, boolean>>({})
  const [testResults, setTestResults] = React.useState<Record<string, DaemonNodeTestResult>>({})
  const [busy, setBusy] = React.useState(false)

  const reload = React.useCallback(async () => {
    setLoading(true)
    try {
      setNodes(await apiDaemonNodes())
      setError(null)
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setLoading(false)
    }
  }, [])

  React.useEffect(() => {
    void reload()
  }, [reload])

  async function run(action: 'add' | 'update' | 'remove', fields: Record<string, unknown>): Promise<boolean> {
    if (busy) return false
    setBusy(true)
    setError(null)
    setMessage(null)
    try {
      await apiDaemonNodeAction(action, fields)
      setMessage(action === 'remove' ? '节点已删除' : '已保存')
      // Fresh config takes effect immediately: reset that node's stream and resnapshot.
      const affected = typeof fields.id === 'string' ? fields.id : ''
      if (affected) resetNodeAfterMutation(affected)
      await reload()
      props.onNodesChanged?.()
      return true
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
      return false
    } finally {
      setBusy(false)
    }
  }

  async function handleSave(): Promise<void> {
    if (!draft) return
    const fields: Record<string, unknown> = {
      id: draft.id.trim(),
      name: draft.name.trim() || draft.id.trim(),
      base_url: draft.base_url.trim(),
    }
    const repos = draft.declared_repos
      .split(/[,.\s]+/)
      .map((r) => r.trim())
      .filter(Boolean)
    // Explicit declarations tri-state: checkbox on = explicit list (removing
    // the last repo leaves a known []), off = restore unknown/absent.
    if (draft.declare) fields.declared_repos = repos
    else if (editingId) fields.clear_declarations = true
    if (draft.clearToken) fields.token = null
    else if (draft.token.trim() !== '') fields.token = draft.token.trim()
    if (await run(editingId ? 'update' : 'add', fields)) {
      setDraft(null)
      setEditingId(null)
    }
  }

  async function handleTest(key: string, fields: Record<string, unknown>): Promise<void> {
    setTesting((prev) => ({ ...prev, [key]: true }))
    try {
      const data = await apiDaemonNodeAction('test', fields)
      const result: DaemonNodeTestResult =
        data.online === true
          ? {
              online: true,
              healthy: data.healthy === true,
              repos: Array.isArray(data.repos) ? (data.repos as string[]) : [],
            }
          : { online: false, error: typeof data.error === 'string' ? data.error : 'node unreachable' }
      setTestResults((prev) => ({ ...prev, [key]: result }))
    } catch (err) {
      setTestResults((prev) => ({
        ...prev,
        [key]: { online: false, error: err instanceof Error ? err.message : String(err) },
      }))
    } finally {
      setTesting((prev) => ({ ...prev, [key]: false }))
    }
  }

  return (
    <>
      <div className="cv-group-head">
        <span>Daemon 节点（{nodes.length}）</span>
        <button
          type="button"
          className="cv-pill"
          onClick={() => {
            setDraft(emptyDraft())
            setEditingId(null)
          }}
        >
          + 新增节点
        </button>
      </div>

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
      {loading ? <div className="cv-hint">读取节点注册表…</div> : null}

      {draft ? (
        <div className="cv-card">
          <div className="cv-card-head">
            <span>{editingId ? `编辑节点 ${editingId}` : '新增节点'}</span>
          </div>
          <div className="cv-task-list">
            <label className="cv-wish-meta">
              节点 ID（稳定标识，勿轻易更改）
              <input
                value={draft.id}
                disabled={Boolean(editingId)}
                onChange={(ev) => setDraft({ ...draft, id: ev.target.value })}
                placeholder="fusion-node-a"
              />
            </label>
            <label className="cv-wish-meta">
              显示名称
              <input value={draft.name} onChange={(ev) => setDraft({ ...draft, name: ev.target.value })} />
            </label>
            <label className="cv-wish-meta">
              Base URL
              <input
                value={draft.base_url}
                onChange={(ev) => setDraft({ ...draft, base_url: ev.target.value })}
                placeholder="https://10.0.0.1:8787"
              />
            </label>
            <label className="cv-wish-meta">
              <input
                type="checkbox"
                checked={draft.declare}
                onChange={(ev) => setDraft({ ...draft, declare: ev.target.checked })}
              />{' '}
              显式声明托管 Repo（取消勾选并保存 = 恢复为未知/未声明）
            </label>
            <label className="cv-wish-meta">
              声明托管的 Repo（逗号分隔 owner/repo；勾选后留空保存 = 显式空列表）
              <input
                value={draft.declared_repos}
                disabled={!draft.declare}
                onChange={(ev) => setDraft({ ...draft, declared_repos: ev.target.value })}
                placeholder="clickvibe/fusion"
              />
            </label>
            <label className="cv-wish-meta">
              Token（只写：留空表示保留现有值；若修改 Base URL，留空会清除旧凭据，避免把旧密钥发到新主机）
              <input
                type="password"
                value={draft.token}
                onChange={(ev) => setDraft({ ...draft, token: ev.target.value })}
                placeholder={editingId ? '已设置（留空保留）' : '可选'}
              />
            </label>
            {editingId ? (
              <label className="cv-wish-meta">
                <input
                  type="checkbox"
                  checked={draft.clearToken}
                  onChange={(ev) => setDraft({ ...draft, clearToken: ev.target.checked })}
                />{' '}
                清除已保存的 Token
              </label>
            ) : null}
          </div>
          <div className="cv-header-actions">
            <button
              type="button"
              className="cv-pill"
              disabled={busy}
              onClick={() => void handleTest('draft', { ...draftFields(draft) })}
            >
              {testing.draft ? '测试中…' : '测试连接'}
            </button>
            <button type="button" className="cv-pill" disabled={busy} onClick={() => void handleSave()}>
              保存
            </button>
            <button
              type="button"
              className="cv-pill"
              onClick={() => {
                setDraft(null)
                setEditingId(null)
              }}
            >
              取消
            </button>
          </div>
          {testResults.draft ? <div className="cv-hint">{testResultLine(testResults.draft)}</div> : null}
        </div>
      ) : null}

      <div className="cv-group-list">
        {nodes.map((node) => (
          <div key={node.id} className="cv-task-item">
            <div className="cv-task-head">
              <span className="cv-task-title">{node.name}</span>
              <span className="cv-pill cv-pill-muted">{node.has_token ? '已设置 Token' : '无 Token'}</span>
            </div>
            <div className="cv-wish-meta cv-mono">
              <span>{node.id}</span>
              <span>{node.base_url}</span>
            </div>
            <div className="cv-wish-meta">
              <span>
                声明：
                {node.declarations_known
                  ? node.declared_repos.length > 0
                    ? node.declared_repos.join('、')
                    : '（显式空列表）'
                  : '未知'}
              </span>
            </div>
            <div className="cv-header-actions">
              <button
                type="button"
                className="cv-pill"
                disabled={busy || testing[node.id] === true}
                onClick={() => void handleTest(node.id, { id: node.id })}
              >
                {testing[node.id] ? '测试中…' : '测连'}
              </button>
              <button
                type="button"
                className="cv-pill"
                disabled={busy}
                onClick={() => {
                  setDraft({
                    id: node.id,
                    name: node.name,
                    base_url: node.base_url,
                    declared_repos: node.declarations_known ? node.declared_repos.join(', ') : '',
                    declare: node.declarations_known,
                    token: '',
                    clearToken: false,
                  })
                  setEditingId(node.id)
                }}
              >
                编辑
              </button>
              <button
                type="button"
                className="cv-pill"
                disabled={busy}
                onClick={() => void run('remove', { id: node.id })}
              >
                删除
              </button>
            </div>
            {testResults[node.id] ? <div className="cv-hint">{testResultLine(testResults[node.id])}</div> : null}
          </div>
        ))}
        {!loading && nodes.length === 0 ? <div className="cv-hint">暂无节点，点击「新增节点」开始配置。</div> : null}
      </div>
    </>
  )
}

function draftFields(draft: DraftNode): Record<string, unknown> {
  return {
    id: draft.id.trim() || undefined,
    base_url: draft.base_url.trim(),
    token: draft.token.trim() !== '' ? draft.token.trim() : undefined,
  }
}
