import { useEffect, useRef, useState } from 'react'
import { canPickDshDirectory, pickDshDirectory, readDshWorkspaces } from '../dsh-bridge.ts'
import type { DshWorkspaceOption, PackSummary, WorkspaceInfo } from '../types.ts'

interface WishComposerProps {
  packs: PackSummary[]
  defaultPack: string
  workspaceInfo?: WorkspaceInfo
  initialPrompt?: string
  initialWorkspace?: string
  busy: boolean
  onCancel: () => void
  onSubmitLocal: (input: {
    title?: string
    prompt: string
    workspace: string
    packId: string
    autoGrill: boolean
  }) => Promise<void>
  onSubmitGitHub: (input: { workspace: string; title: string; body: string; autoGrill: boolean }) => Promise<void>
}

export function WishComposer(props: WishComposerProps) {
  const [dshWorkspaces, setDshWorkspaces] = useState<DshWorkspaceOption[]>([])
  const [workspace, setWorkspace] = useState(props.initialWorkspace ?? '')
  const [manualMode, setManualMode] = useState(false)
  const [carrier, setCarrier] = useState<'local' | 'github'>('local')
  const [prompt, setPrompt] = useState(props.initialPrompt ?? '')
  const [title, setTitle] = useState('')
  const [packId, setPackId] = useState(
    props.workspaceInfo?.github ? 'software-delivery' : props.defaultPack || 'general-dag',
  )
  const [autoGrill, setAutoGrill] = useState(true)
  const [picking, setPicking] = useState(false)
  const promptRef = useRef<HTMLTextAreaElement | null>(null)

  useEffect(() => {
    promptRef.current?.focus()
  }, [])

  useEffect(() => {
    const { workspaces, activeWorkspace } = readDshWorkspaces()
    setDshWorkspaces(workspaces)
    if (!props.initialWorkspace && activeWorkspace) {
      setWorkspace(activeWorkspace.path)
    } else if (props.initialWorkspace) {
      setWorkspace(props.initialWorkspace)
    }
    if (workspaces.length === 0) {
      setManualMode(true)
    }
  }, [props.initialWorkspace])

  useEffect(() => {
    if (props.initialPrompt !== undefined) {
      setPrompt(props.initialPrompt)
    }
  }, [props.initialPrompt])

  const githubReady = Boolean(
    props.workspaceInfo?.github?.ghAvailable &&
      (!workspace || workspace === props.workspaceInfo.path || workspace === props.workspaceInfo.canonicalPath),
  )

  const packList =
    props.packs.length > 0
      ? props.packs
      : [
          {
            id: 'software-delivery',
            name: '软件交付 (Grill + PR Analyze)',
            description: '代码调研、契约锁任务与严格审查闭环',
          },
          { id: 'general-dag', name: '通用任务编排 (DAG)', description: '调研澄清后按 DAG 无人执行并验收' },
        ]

  const effectiveTitle =
    title.trim() ||
    prompt
      .trim()
      .split(/\r?\n/, 1)[0]
      .replace(/^#+\s*/, '')
      .trim()
      .slice(0, 60)

  const canSubmit = prompt.trim().length > 0 && workspace.trim().length > 0 && !props.busy

  async function handlePickDir() {
    setPicking(true)
    try {
      const chosen = await pickDshDirectory()
      if (chosen) {
        setWorkspace(chosen)
        setManualMode(true)
      }
    } finally {
      setPicking(false)
    }
  }

  async function submit() {
    if (!canSubmit) return
    if (carrier === 'github' && githubReady) {
      await props.onSubmitGitHub({
        workspace: workspace.trim(),
        title: effectiveTitle || '新事项',
        body: prompt.trim(),
        autoGrill,
      })
      return
    }
    await props.onSubmitLocal({
      title: title.trim() || undefined,
      prompt: prompt.trim(),
      workspace: workspace.trim(),
      packId,
      autoGrill,
    })
  }

  return (
    <div className="cv-card">
      <div className="cv-card-head">
        <button type="button" className="cv-icon-btn" onClick={props.onCancel}>
          ← 返回
        </button>
        <span className="cv-section-title">新建事项</span>
      </div>

      {githubReady ? (
        <div className="cv-field">
          <span className="cv-label">承载方式</span>
          <div className="cv-segmented">
            <button
              type="button"
              className="cv-seg-btn"
              data-active={carrier === 'local' ? 'true' : 'false'}
              onClick={() => setCarrier('local')}
            >
              仅本地事项
            </button>
            <button
              type="button"
              className="cv-seg-btn"
              data-active={carrier === 'github' ? 'true' : 'false'}
              onClick={() => setCarrier('github')}
            >
              同时创建 GitHub Issue
            </button>
          </div>
          <span className="cv-hint">
            {carrier === 'github'
              ? `将在 ${props.workspaceInfo?.github?.repoKey} 创建真实 GitHub Issue`
              : '仅保存在本机 SQLite，不写入 GitHub 仓库'}
          </span>
        </div>
      ) : null}

      <div className="cv-field">
        <label className="cv-label" htmlFor="cv-wish-title">
          标题{carrier === 'github' ? '' : '（可选）'}
        </label>
        <input
          id="cv-wish-title"
          className="cv-input"
          placeholder="留空则自动根据正文首行生成标题"
          value={title}
          onChange={(e) => setTitle(e.target.value)}
        />
      </div>

      <div className="cv-field">
        <label className="cv-label" htmlFor="cv-wish-prompt">
          目标与背景描述
        </label>
        <textarea
          ref={promptRef}
          id="cv-wish-prompt"
          className="cv-textarea"
          rows={5}
          placeholder="描述你想达成什么结果或背景上下文（无需写细，Planner 会先只读调研现场，再把关键取舍整理成决策卡）…"
          value={prompt}
          onChange={(e) => setPrompt(e.target.value)}
          onKeyDown={(e) => {
            if ((e.metaKey || e.ctrlKey) && e.key === 'Enter' && canSubmit) {
              e.preventDefault()
              void submit()
            }
          }}
        />
        <span className="cv-hint">支持 ⌘/Ctrl + Enter 直接提交</span>
      </div>

      <div className="cv-field">
        <div className="cv-card-head">
          <label className="cv-label" htmlFor="cv-wish-ws">
            所属项目目录
          </label>
          <div className="cv-row">
            {canPickDshDirectory() ? (
              <button
                type="button"
                className="cv-btn cv-btn-sm"
                disabled={picking}
                onClick={() => void handlePickDir()}
              >
                {picking ? '选择中…' : '浏览目录…'}
              </button>
            ) : null}
            {dshWorkspaces.length > 0 ? (
              <button type="button" className="cv-icon-btn" onClick={() => setManualMode((v) => !v)}>
                {manualMode ? '选已有工作区' : '手动路径'}
              </button>
            ) : null}
          </div>
        </div>

        {!manualMode && dshWorkspaces.length > 0 ? (
          <select
            id="cv-wish-ws"
            className="cv-select"
            value={dshWorkspaces.some((w) => w.path === workspace) ? workspace : ''}
            onChange={(e) => setWorkspace(e.target.value)}
          >
            {dshWorkspaces.map((ws) => (
              <option key={ws.workspaceId} value={ws.path}>
                {ws.isCurrent ? '当前 · ' : ''}
                {ws.title} ({ws.path})
              </option>
            ))}
          </select>
        ) : (
          <input
            id="cv-wish-ws"
            className="cv-input"
            placeholder="/Users/.../your-project"
            value={workspace}
            onChange={(e) => setWorkspace(e.target.value)}
          />
        )}
      </div>

      {carrier === 'local' ? (
        <div className="cv-field">
          <span className="cv-label">交付工作流</span>
          <div className="cv-pack-grid">
            {packList.map((pack) => (
              <button
                key={pack.id}
                type="button"
                className="cv-pack-option"
                data-selected={packId === pack.id ? 'true' : 'false'}
                onClick={() => setPackId(pack.id)}
              >
                <span className="cv-task-title">{pack.name}</span>
                <span className="cv-hint">{pack.description}</span>
              </button>
            ))}
          </div>
        </div>
      ) : null}

      <label className="cv-row cv-hint" style={{ cursor: 'pointer' }}>
        <input type="checkbox" checked={autoGrill} onChange={(e) => setAutoGrill(e.target.checked)} />
        <span>创建后立即启动 Planner 调研（Grill）</span>
      </label>

      <div className="cv-row" style={{ justifyContent: 'flex-end', paddingTop: 4 }}>
        <button type="button" className="cv-btn" disabled={props.busy} onClick={props.onCancel}>
          取消
        </button>
        <button type="button" className="cv-btn cv-btn-primary" disabled={!canSubmit} onClick={() => void submit()}>
          {props.busy
            ? '正在提交…'
            : carrier === 'github' && githubReady
              ? autoGrill
                ? '创建 GitHub Issue 并调研'
                : '创建 GitHub Issue'
              : autoGrill
                ? '创建事项并开始调研'
                : '保存为本地草稿'}
        </button>
      </div>
    </div>
  )
}
