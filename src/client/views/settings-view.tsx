import { useCallback, useEffect, useState } from 'react'
import { apiGetDriverModels } from '../api.ts'
import type {
  AgentMode,
  ConfigPayload,
  DiscoveredModelOption,
  DriverKind,
  DriverModelCatalog,
  RoleBinding,
  RoleName,
} from '../types.ts'

interface SettingsViewProps {
  config: ConfigPayload | null
  busy: boolean
  onBack: () => void
  onRefreshProbe: () => Promise<void>
  onApplyPreset: (presetId: string) => Promise<void>
  onSaveRole: (role: RoleName, binding: RoleBinding) => Promise<void>
  onSavePolicy: (patch: { maxReviewRounds?: number; defaultPack?: string }) => Promise<void>
}

const ROLE_META: Record<RoleName, { title: string; desc: string }> = {
  planner: { title: 'Planner · 需求澄清与编排大脑', desc: '负责先只读调研、收敛关键取舍并编译零歧义契约' },
  executor: { title: 'Executor · 静默施工 Worker', desc: '按锁定契约与 DAG 自主执行任务与返工' },
  reviewer: { title: 'Reviewer · 验收审查把关', desc: '对照契约与证据验收成果，默认可跟随 Planner' },
}

const DEFAULT_THOUGHT_LEVELS = [
  { value: 'low', label: 'low' },
  { value: 'medium', label: 'medium' },
  { value: 'high', label: 'high' },
  { value: 'xhigh', label: 'xhigh' },
]

const CUSTOM_SENTINEL = '__custom__'

function roleDriverId(binding: RoleBinding): string {
  return binding.driver === 'acp' && binding.preset ? `acp:${binding.preset}` : binding.driver
}

function groupModelOptions(models: DiscoveredModelOption[]): Array<{ group?: string; items: DiscoveredModelOption[] }> {
  const hasGroups = models.some((m) => Boolean(m.group))
  if (!hasGroups) return [{ items: models }]
  const map = new Map<string, DiscoveredModelOption[]>()
  for (const m of models) {
    const key = m.group || '其他'
    const list = map.get(key)
    if (list) list.push(m)
    else map.set(key, [m])
  }
  return [...map.entries()].map(([group, items]) => ({ group, items }))
}

function resolveThoughtOptions(
  catalog: DriverModelCatalog | undefined,
  selectedModelId: string | undefined,
): Array<{ value: string; label: string }> {
  if (!catalog) return DEFAULT_THOUGHT_LEVELS
  const targetModelId = selectedModelId || catalog.defaultModel
  const matched = targetModelId ? catalog.models.find((m) => m.id === targetModelId) : undefined
  if (matched?.reasoningLevels && matched.reasoningLevels.length > 0) {
    return matched.reasoningLevels.map((value) => {
      const named = catalog.thoughtLevels?.find((t) => t.value === value)
      return named ?? { value, label: value }
    })
  }
  if (catalog.thoughtLevels && catalog.thoughtLevels.length > 0) {
    return catalog.thoughtLevels
  }
  return DEFAULT_THOUGHT_LEVELS
}

export function SettingsView(props: SettingsViewProps) {
  const { config, busy } = props
  const [catalogs, setCatalogs] = useState<Record<string, DriverModelCatalog>>({})
  const [loadingDrivers, setLoadingDrivers] = useState<Record<string, boolean>>({})
  const [customOpen, setCustomOpen] = useState<Record<RoleName, boolean>>({
    planner: false,
    executor: false,
    reviewer: false,
  })
  const [draftModels, setDraftModels] = useState<Record<RoleName, string>>({
    planner: '',
    executor: '',
    reviewer: '',
  })

  const fetchCatalog = useCallback(async (driverId: string, force = false) => {
    if (!driverId || driverId === 'inherit') return
    setLoadingDrivers((prev) => ({ ...prev, [driverId]: true }))
    try {
      const catalog = await apiGetDriverModels(driverId, force)
      setCatalogs((prev) => ({ ...prev, [driverId]: catalog }))
    } catch (err) {
      setCatalogs((prev) => ({
        ...prev,
        [driverId]: {
          driverId,
          source: 'fallback',
          models: [],
          error: err instanceof Error ? err.message : String(err),
          fetchedAt: new Date().toISOString(),
        },
      }))
    } finally {
      setLoadingDrivers((prev) => ({ ...prev, [driverId]: false }))
    }
  }, [])

  const activeDriverKey = config
    ? [...new Set((['planner', 'executor', 'reviewer'] as RoleName[]).map((r) => roleDriverId(config.config.roles[r])))]
        .filter((id) => id !== 'inherit')
        .sort()
        .join(',')
    : ''

  useEffect(() => {
    if (!config) return
    setDraftModels({
      planner: config.config.roles.planner.model ?? '',
      executor: config.config.roles.executor.model ?? '',
      reviewer: config.config.roles.reviewer.model ?? '',
    })
  }, [config])

  useEffect(() => {
    if (!activeDriverKey) return
    for (const driverId of activeDriverKey.split(',')) {
      if (!catalogs[driverId] && !loadingDrivers[driverId]) {
        void fetchCatalog(driverId, false)
      }
    }
  }, [activeDriverKey, catalogs, loadingDrivers, fetchCatalog])

  if (!config) {
    return <div className="cv-hint">正在加载配置…</div>
  }

  async function handleRefreshAll() {
    await props.onRefreshProbe()
    if (activeDriverKey) {
      await Promise.all(activeDriverKey.split(',').map((id) => fetchCatalog(id, true)))
    }
  }

  return (
    <>
      <div className="cv-card">
        <div className="cv-card-head">
          <button type="button" className="cv-icon-btn" onClick={props.onBack}>
            ← 返回事项
          </button>
          <button type="button" className="cv-btn cv-btn-sm" disabled={busy} onClick={() => void handleRefreshAll()}>
            重新检测 CLI 与模型
          </button>
        </div>
        <div className="cv-section-title">角色与执行设置</div>
        <div className="cv-hint">
          配置文件：<span className="cv-mono">{config.configPath}</span>（修改即时热生效，免重启）
        </div>
      </div>

      {config.presets && config.presets.length > 0 ? (
        <section className="cv-card">
          <div className="cv-section-title">一键角色预设</div>
          <div className="cv-pack-grid">
            {config.presets.map((preset) => (
              <button
                key={preset.id}
                type="button"
                className="cv-pack-option"
                disabled={busy}
                onClick={() => void props.onApplyPreset(preset.id)}
              >
                <span className="cv-task-title">{preset.label}</span>
                <span className="cv-hint">{preset.description}</span>
              </button>
            ))}
          </div>
        </section>
      ) : null}

      {(['planner', 'executor', 'reviewer'] as RoleName[]).map((role) => {
        const current = config.config.roles[role]
        const selectedId = roleDriverId(current)
        const probeEntry = config.probe.drivers.find((d) => d.id === selectedId)
        const catalog = catalogs[selectedId]
        const isLoadingModels = Boolean(loadingDrivers[selectedId])
        const discoveredModels = catalog?.models ?? []
        const currentModel = current.model ?? ''
        const hasCurrentInList = currentModel === '' || discoveredModels.some((m) => m.id === currentModel)
        const groups = groupModelOptions(discoveredModels)
        const thoughtOptions = resolveThoughtOptions(catalog, current.model)
        const isCustomMode = customOpen[role]
        const modelChanged = (draftModels[role] ?? '').trim() !== currentModel.trim()

        return (
          <section key={role} className="cv-card">
            <div>
              <div className="cv-section-title">{ROLE_META[role].title}</div>
              <div className="cv-hint">{ROLE_META[role].desc}</div>
            </div>

            <div className="cv-field">
              <label className="cv-label" htmlFor={`cv-driver-${role}`}>
                执行后端
              </label>
              <select
                id={`cv-driver-${role}`}
                className="cv-select"
                disabled={busy}
                value={selectedId}
                onChange={(e) => {
                  const val = e.target.value
                  setCustomOpen((prev) => ({ ...prev, [role]: false }))
                  if (val === 'inherit') {
                    void props.onSaveRole(role, { driver: 'inherit' })
                  } else if (val.startsWith('acp:')) {
                    void props.onSaveRole(role, {
                      ...current,
                      driver: 'acp',
                      preset: val.slice(4),
                      model: undefined,
                    })
                  } else {
                    void props.onSaveRole(role, {
                      ...current,
                      driver: val as DriverKind,
                      preset: undefined,
                      model: undefined,
                    })
                  }
                }}
              >
                {role === 'reviewer' ? <option value="inherit">跟随 Planner 配置</option> : null}
                {config.probe.drivers.map((d) => (
                  <option key={d.id} value={d.id}>
                    {d.available ? '● ' : '○ '}
                    {d.label}
                  </option>
                ))}
              </select>
              {probeEntry ? (
                <div
                  className="cv-hint"
                  style={probeEntry.available ? undefined : { color: 'var(--dsw-alias-state-warn-label)' }}
                >
                  {probeEntry.available ? '● 已就绪：' : '○ 未检测到：'}
                  {probeEntry.hint}
                </div>
              ) : null}
            </div>

            {current.driver !== 'inherit' ? (
              <>
                <div className="cv-field">
                  <div className="cv-card-head">
                    <label className="cv-label" htmlFor={`cv-model-${role}`}>
                      模型
                    </label>
                    <div className="cv-row">
                      <span className="cv-hint">
                        {isLoadingModels
                          ? '正在抓取模型…'
                          : catalog
                            ? discoveredModels.length > 0
                              ? `已抓取 ${discoveredModels.length} 个`
                              : '未抓取到列表'
                            : ''}
                      </span>
                      <button
                        type="button"
                        className="cv-icon-btn"
                        title="刷新该后端可用模型列表"
                        disabled={busy || isLoadingModels}
                        onClick={() => void fetchCatalog(selectedId, true)}
                      >
                        ↻
                      </button>
                    </div>
                  </div>

                  {!isCustomMode ? (
                    <select
                      id={`cv-model-${role}`}
                      className="cv-select"
                      disabled={busy}
                      value={currentModel}
                      onChange={(e) => {
                        const val = e.target.value
                        if (val === CUSTOM_SENTINEL) {
                          setDraftModels((prev) => ({ ...prev, [role]: currentModel }))
                          setCustomOpen((prev) => ({ ...prev, [role]: true }))
                          return
                        }
                        void props.onSaveRole(role, { ...current, model: val })
                      }}
                    >
                      <option value="">
                        {catalog?.defaultModel ? `跟随默认 (${catalog.defaultModel})` : '跟随该后端默认模型'}
                      </option>
                      {!hasCurrentInList ? <option value={currentModel}>自定义：{currentModel}</option> : null}
                      {groups.map((grp, idx) =>
                        grp.group ? (
                          <optgroup key={grp.group} label={grp.group}>
                            {grp.items.map((m) => (
                              <option key={m.id} value={m.id}>
                                {m.label}
                              </option>
                            ))}
                          </optgroup>
                        ) : (
                          grp.items.map((m) => (
                            <option key={`${idx}-${m.id}`} value={m.id}>
                              {m.label}
                            </option>
                          ))
                        ),
                      )}
                      <option value={CUSTOM_SENTINEL}>✎ 手动输入自定义模型 ID…</option>
                    </select>
                  ) : (
                    <div className="cv-row">
                      <input
                        id={`cv-model-${role}`}
                        className="cv-input"
                        disabled={busy}
                        placeholder="输入自定义模型 ID（留空使用默认）"
                        value={draftModels[role] ?? ''}
                        onChange={(e) => setDraftModels((prev) => ({ ...prev, [role]: e.target.value }))}
                        onKeyDown={(e) => {
                          if (e.key === 'Enter') {
                            void props
                              .onSaveRole(role, { ...current, model: draftModels[role].trim() })
                              .then(() => setCustomOpen((prev) => ({ ...prev, [role]: false })))
                          }
                        }}
                      />
                      <button
                        type="button"
                        className="cv-btn cv-btn-primary cv-btn-sm"
                        disabled={busy || !modelChanged}
                        onClick={() =>
                          void props
                            .onSaveRole(role, { ...current, model: draftModels[role].trim() })
                            .then(() => setCustomOpen((prev) => ({ ...prev, [role]: false })))
                        }
                      >
                        保存
                      </button>
                      <button
                        type="button"
                        className="cv-btn cv-btn-sm"
                        disabled={busy}
                        onClick={() => setCustomOpen((prev) => ({ ...prev, [role]: false }))}
                      >
                        返回列表
                      </button>
                    </div>
                  )}

                  {catalog?.error ? <div className="cv-hint">{catalog.error}</div> : null}
                </div>

                <div className="cv-role-grid">
                  <div className="cv-field">
                    <label className="cv-label" htmlFor={`cv-mode-${role}`}>
                      权限模式
                    </label>
                    <select
                      id={`cv-mode-${role}`}
                      className="cv-select"
                      disabled={busy}
                      value={current.mode ?? (role === 'executor' ? 'auto' : 'plan')}
                      onChange={(e) => void props.onSaveRole(role, { ...current, mode: e.target.value as AgentMode })}
                    >
                      <option value="plan">plan（只读调研）</option>
                      <option value="auto">auto（自主执行）</option>
                      <option value="accept-edits">accept-edits</option>
                      <option value="default">default</option>
                    </select>
                  </div>

                  <div className="cv-field">
                    <label className="cv-label" htmlFor={`cv-thought-${role}`}>
                      思考深度
                    </label>
                    <select
                      id={`cv-thought-${role}`}
                      className="cv-select"
                      disabled={busy}
                      value={current.thoughtLevel ?? ''}
                      onChange={(e) =>
                        void props.onSaveRole(role, {
                          ...current,
                          thoughtLevel: e.target.value,
                        })
                      }
                    >
                      <option value="">默认</option>
                      {thoughtOptions.map((opt) => (
                        <option key={opt.value} value={opt.value}>
                          {opt.label}
                        </option>
                      ))}
                      {current.thoughtLevel && !thoughtOptions.some((o) => o.value === current.thoughtLevel) ? (
                        <option value={current.thoughtLevel}>{current.thoughtLevel}</option>
                      ) : null}
                    </select>
                  </div>
                </div>
              </>
            ) : null}
          </section>
        )
      })}

      <section className="cv-card">
        <div className="cv-section-title">全局交付策略</div>
        <div className="cv-role-grid">
          <div className="cv-field">
            <label className="cv-label" htmlFor="cv-default-pack">
              默认工作流包
            </label>
            <select
              id="cv-default-pack"
              className="cv-select"
              disabled={busy}
              value={config.config.defaultPack}
              onChange={(e) => void props.onSavePolicy({ defaultPack: e.target.value })}
            >
              {config.packs.map((p) => (
                <option key={p.id} value={p.id}>
                  {p.name}
                </option>
              ))}
            </select>
          </div>
          <div className="cv-field">
            <label className="cv-label" htmlFor="cv-max-rounds">
              最大审查返工轮数
            </label>
            <select
              id="cv-max-rounds"
              className="cv-select"
              disabled={busy}
              value={String(config.config.maxReviewRounds)}
              onChange={(e) => void props.onSavePolicy({ maxReviewRounds: Number(e.target.value) })}
            >
              {[1, 2, 3, 4, 5].map((n) => (
                <option key={n} value={String(n)}>
                  {n} 轮
                </option>
              ))}
            </select>
          </div>
        </div>
      </section>
    </>
  )
}
