import { RefreshCw } from 'lucide-react'
import { FeedbackBox, ModelEditor } from './RunnerManagementControls'
import RunnerManagementCard from './RunnerManagementCard'
import { WarningList } from './RunnerPathPanel'
import { Badge } from './RuntimePresentation'
import { formatModelSpec, modelPayload } from './runnerManagementModel'
import useRunnerManagement from './useRunnerManagement'

// Issue #1088: 系统与管理 → Runner 探针与路径配置.
// Self-contained (no required props) management view over the shipped #1082
// API plus GET /api/status for online capability facts:
//   GET/PUT/DELETE /api/models/config...
//   GET/PUT        /api/runners/paths/{id}
// Data/actions live in useRunnerManagement; this file renders the global
// fallback panel, diagnostics and per-Runner cards.
export default function RunnerManagement() {
  const {
    runners,
    runnerList,
    online,
    unknownOnline,
    statusInfo,
    models,
    modelsInfo,
    paths,
    savingModels,
    modelFeedback,
    globalModel,
    globalMismatch,
    refreshing,
    refresh,
    loadStatus,
    loadModels,
    saveModel,
    addPath,
    removePath,
    retestPath,
    refreshPath,
  } = useRunnerManagement()

  return (
    <section aria-label="Runner 探针与路径配置" data-testid="runner-management" className="space-y-4">
      <div className="flex flex-wrap items-center gap-2">
        <div className="min-w-0">
          <h2 className="text-base font-semibold">Runner 探针与路径配置</h2>
          <p className="text-xs text-inkMuted">
            管理全局兜底模型、各 Runner 默认模型、AI CLI 探针/沙箱自检与两类自定义补充路径；日常只读状态请见「Runner 与 Team」。
          </p>
        </div>
        <span className="text-xs text-inkMuted" data-testid="management-meta">
          {statusInfo.loadedAt ? `Runner 更新于 ${statusInfo.loadedAt}` : statusInfo.loading ? 'Runner 读取中…' : ''}
          {modelsInfo.loadedAt ? ` · 模型更新于 ${modelsInfo.loadedAt}` : modelsInfo.loading ? ' · 模型读取中…' : ''}
        </span>
        <button
          type="button"
          data-testid="management-refresh"
          onClick={() => void refresh()}
          aria-busy={refreshing}
          className="ml-auto flex cursor-pointer items-center gap-1.5 rounded-lg border border-line px-3 py-1.5 text-sm hover:bg-surface"
        >
          <RefreshCw size={14} /> {refreshing ? '刷新中…' : '刷新'}
        </button>
      </div>

      {statusInfo.error && (
        <div role="alert" data-testid="management-status-error" className="space-y-1 rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          <p className="break-words">{statusInfo.error}</p>
          {statusInfo.stale && (
            <p className="text-xs">
              刷新失败：保留上次成功读取的 Runner 状态与路径配置，下方显示内容可能不是最新实时状态。
            </p>
          )}
          <button type="button" onClick={() => void loadStatus()} className="rounded-md border border-danger/40 px-2 py-0.5 text-xs">
            重试读取 Runner 状态
          </button>
        </div>
      )}
      {statusInfo.problems.length > 0 && (
        <div role="alert" data-testid="management-status-problems" className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          <div className="mb-1 font-medium">GET /api/status Runner 资料格式异常（已忽略无效字段）</div>
          <ul className="list-disc space-y-1 pl-5 text-xs">
            {statusInfo.problems.map((problem, index) => <li key={index}>{problem}</li>)}
          </ul>
        </div>
      )}
      {modelsInfo.error && (
        <div role="alert" data-testid="management-models-error" className="space-y-1 rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          <p className="break-words">{modelsInfo.error}</p>
          {modelsInfo.stale && (
            <p className="text-xs">刷新失败：保留上次成功读取的模型配置；下方保存状态可能不是服务端最新值。</p>
          )}
          <button type="button" onClick={() => void loadModels()} className="rounded-md border border-danger/40 px-2 py-0.5 text-xs">
            重试读取模型配置
          </button>
        </div>
      )}
      {modelsInfo.invalidFields.length > 0 && (
        <div role="alert" data-testid="management-models-warning" className="rounded-lg bg-accentSoft px-3 py-2 text-sm text-ink">
          模型配置部分内容格式异常，未作为有效配置展示：{modelsInfo.invalidFields.join('、')}
          {modelsInfo.globalInvalid && '；全局兜底模型状态未知，已禁用编辑。'}
        </div>
      )}
      {unknownOnline > 0 && (
        <div role="status" data-testid="management-capability-unknown" className="rounded-lg bg-surfaceRaised px-3 py-2 text-sm text-inkMuted">
          有 {unknownOnline} 台在线 Runner 未上报 AI CLI 探针（旧版 Runner 或探针未完成）：能力保持未知，不计入在线可用数量，也不会被当作可用。
        </div>
      )}

      <section
        aria-label="全局兜底模型"
        data-testid="global-model-section"
        className="space-y-3 rounded-lg border border-line bg-surfaceRaised p-3"
      >
        <div className="flex flex-wrap items-start justify-between gap-2">
          <div>
            <h3 className="text-sm font-semibold">全局兜底模型（先选 CLI → 再选模型）</h3>
            <p className="text-xs text-inkMuted">
              优先级：项目内具体身份 &gt; 项目兜底 &gt; Runner 默认 &gt; 全局兜底。下拉项标注在线可用 Runner 数量。
            </p>
          </div>
          <div className="flex flex-wrap gap-1.5 text-xs">
            <Badge>{`在线 Runner ${online.length} 台`}</Badge>
            {online.length > 0 && <Badge>{`其中能力未知 ${unknownOnline} 台`}</Badge>}
          </div>
        </div>
        {!models && modelsInfo.loading && <p className="text-sm text-inkMuted">正在读取模型配置…</p>}
        {!models && !modelsInfo.loading && modelsInfo.error && (
          <p className="text-sm text-inkMuted">模型配置尚未成功读取，当前已保存状态未知，不能视为未设置。</p>
        )}
        {models && (
          <>
            <ModelEditor
              testPrefix="global"
              saved={modelsInfo.globalInvalid ? null : globalModel}
              runners={runnerList}
              disabled={modelsInfo.globalInvalid}
              saving={savingModels.global === true}
              allowClear={!modelsInfo.globalInvalid}
              onSave={(model) =>
                saveModel(
                  'global',
                  null,
                  modelPayload(model.cli, model.model ?? '', models.global),
                  false,
                )
              }
              onClear={() => saveModel('global', null, null, true)}
            />
            <FeedbackBox feedback={modelFeedback.global ?? null} testId="global-model-feedback" />
            {globalMismatch && globalMismatch.online === 0 && (
              <WarningList
                title="能力失配告警：当前没有在线 Runner，无法验证全局兜底模型"
                items={[{ key: 'no-online', text: `全局兜底模型 ${formatModelSpec(globalModel)} 暂无在线 Runner 可匹配。` }]}
                testId="global-model-mismatch"
              />
            )}
            {globalMismatch && globalMismatch.online > 0 && globalMismatch.items.length > 0 && (
              <WarningList
                title={
                  globalMismatch.available === 0
                    ? '能力失配告警：全局兜底模型无在线 Runner 满足'
                    : `能力失配提示：部分在线 Runner 不满足全局兜底模型（${globalMismatch.available}/${globalMismatch.online} 台可用）`
                }
                items={globalMismatch.items}
                testId="global-model-mismatch"
              />
            )}
            {globalMismatch && globalMismatch.online > 0 && globalMismatch.items.length === 0 && (
              <p data-testid="global-model-match" className="text-xs text-ok">
                全局兜底模型 {formatModelSpec(globalModel)} 当前在线 Runner 均可满足（{globalMismatch.available}/{globalMismatch.online}）。
              </p>
            )}
          </>
        )}
      </section>

      <div className="space-y-2">
        <h3 className="text-sm font-semibold">Runner 列表与默认模型 / 探针 / 自定义路径</h3>
        {runners === null && statusInfo.loading && (
          <p className="text-sm text-inkMuted">正在加载 Runner 列表（GET /api/status）…</p>
        )}
        {runners === null && !statusInfo.loading && statusInfo.error && (
          <p className="text-sm text-inkMuted">尚未成功读取 Runner 状态，无法显示 Runner 卡片，可点击重试。</p>
        )}
        {runners !== null && runnerList.length === 0 && !statusInfo.error && (
          <p className="text-sm text-inkMuted">暂无已注册 Runner 上报。</p>
        )}
        {runners !== null && runnerList.length > 0 && (
          <div className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,26rem),1fr))] items-start gap-3">
            {runnerList.map((runner) => {
              const id = runner.id
              const pathState = paths[id]
              const savedRunnerModel = models?.runners[id] ?? null
              return (
                <RunnerManagementCard
                  key={id}
                  runner={runner}
                  allRunners={runnerList}
                  pathState={pathState}
                  savedRunnerModel={savedRunnerModel}
                  globalModel={globalModel}
                  modelsLoaded={Boolean(models)}
                  savingModel={savingModels[`runner:${id}`] === true}
                  feedback={modelFeedback[`runner:${id}`] ?? null}
                  onSaveModel={(model) =>
                    saveModel(
                      `runner:${id}`,
                      id,
                      modelPayload(model.cli, model.model ?? '', savedRunnerModel),
                      false,
                    )
                  }
                  onClearModel={() => saveModel(`runner:${id}`, id, null, true)}
                  onAddPath={(kind, path) => addPath(id, kind, path)}
                  onRemovePath={(kind, index) => removePath(id, kind, index)}
                  onRetestPath={() => retestPath(id)}
                  onRefreshPath={() => refreshPath(id)}
                />
              )
            })}
          </div>
        )}
      </div>
    </section>
  )
}
