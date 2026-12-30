import type { IdentityModelView, RunnerPathKind } from '../../api/types'
import {
  effectiveRunnerModel,
  formatModelSpec,
  matchModelOnRunner,
  type Feedback,
  type RunnerPathUiState,
} from './runnerManagementModel'
import { FeedbackBox, ModelEditor } from './RunnerManagementControls'
import ProbeDetails from './RunnerProbeDetails'
import { RunnerPathPanel, StatusBadge } from './RunnerPathPanel'
import type { RuntimeRunner } from './runtimeModel'

// Issue #1088: one Runner management card — effective/default model,
// probe/sandbox details and pushed custom-path management. The saved config
// and the live online capability assessment stay independent so a failed
// save keeps the last valid config visible.
export default function RunnerManagementCard({
  runner,
  allRunners,
  pathState,
  savedRunnerModel,
  globalModel,
  modelsLoaded,
  savingModel,
  feedback,
  onSaveModel,
  onClearModel,
  onAddPath,
  onRemovePath,
  onRetestPath,
  onRefreshPath,
}: {
  runner: RuntimeRunner
  allRunners: RuntimeRunner[]
  pathState: RunnerPathUiState | undefined
  savedRunnerModel: IdentityModelView | null
  globalModel: IdentityModelView | null
  modelsLoaded: boolean
  savingModel: boolean
  feedback: Feedback | null
  onSaveModel: (model: IdentityModelView) => Promise<boolean>
  onClearModel: () => Promise<boolean>
  onAddPath: (kind: RunnerPathKind, path: string) => Promise<boolean>
  onRemovePath: (kind: RunnerPathKind, index: number) => Promise<boolean>
  onRetestPath: () => Promise<boolean>
  onRefreshPath: () => void
}) {
  const id = runner.id
  const effective = effectiveRunnerModel(globalModel, savedRunnerModel)
  const match = effective.model ? matchModelOnRunner(runner, effective.model) : null
  const platform = runner.capabilities?.platform
    ? `${runner.capabilities.platform.goos}/${runner.capabilities.platform.goarch}`
    : '平台未知'
  const sourceLabel =
    effective.source === 'runner'
      ? 'Runner 默认模型'
      : effective.source === 'global'
        ? '继承全局兜底'
        : '未设置'
  const effectiveDisplay =
    effective.source === 'none'
      ? '未设置（无 Runner 默认模型，也无全局兜底）'
      : `${sourceLabel}：${formatModelSpec(effective.model)}`
  const mismatchTone =
    runner.online === false
      ? 'offline'
      : match?.state === 'unavailable'
        ? 'off'
        : match?.state === 'unknown'
          ? 'unknown'
          : match?.state === 'available'
            ? 'ok'
            : 'none'

  return (
    <article
      data-testid="management-runner"
      data-runner-id={id}
      className={`min-w-0 space-y-2.5 rounded-lg border border-line p-3 ${
        runner.online === false ? 'bg-surface' : 'bg-surfaceRaised'
      }`}
    >
      <div className="flex flex-wrap items-start justify-between gap-2">
        <div className="min-w-0">
          <h4 className="break-all text-sm font-semibold">
            {runner.name ? runner.name : id}
          </h4>
          {runner.name && <div className="break-all font-mono text-xs text-inkMuted">{id}</div>}
          <div className="mt-0.5 flex flex-wrap items-center gap-1.5 text-xs text-inkMuted">
            <StatusBadge runner={runner} />
            <span>{platform}</span>
            <span>版本：{runner.version || '未上报'}</span>
          </div>
        </div>
      </div>

      <div data-testid="runner-effective-model" className="space-y-1 rounded-md bg-surface p-2 text-xs">
        <p className="font-medium break-words">
          {effective.source === 'runner'
            ? `生效模型：${effectiveDisplay}`
            : effective.source === 'global'
              ? `生效模型：${effectiveDisplay}（Runner 未设置默认模型）`
              : `生效模型：${effectiveDisplay}`}
        </p>
        {mismatchTone === 'offline' && effective.model && (
          <p role="status" data-testid="runner-model-warning" className="text-inkMuted">
            Runner 离线：已保存/继承的模型配置保留，但当前无法验证能力；上线后按实际探测生效。
          </p>
        )}
        {mismatchTone === 'off' && (
          <p role="alert" data-testid="runner-model-mismatch" className="text-danger">
            能力失配：{sourceLabel} {formatModelSpec(effective.model)} 不可用——{match?.reason}
          </p>
        )}
        {mismatchTone === 'unknown' && (
          <p role="status" data-testid="runner-model-unknown" className="text-inkMuted">
            能力未知：{sourceLabel} {formatModelSpec(effective.model)} 无法确认——{match?.reason}
          </p>
        )}
        {mismatchTone === 'ok' && (
          <p data-testid="runner-model-ok" className="text-ok">
            当前在线 Runner 满足 {sourceLabel} 的模型能力。
          </p>
        )}
      </div>

      {modelsLoaded ? (
        <ModelEditor
          testPrefix={id}
          saved={savedRunnerModel}
          runners={allRunners}
          disabled={false}
          saving={savingModel}
          allowClear={savedRunnerModel !== null}
          onSave={onSaveModel}
          onClear={onClearModel}
        />
      ) : (
        <p className="text-xs text-inkMuted">
          模型配置尚未成功读取，Runner 默认模型当前状态未知。
        </p>
      )}
      <FeedbackBox feedback={feedback} testId="runner-model-feedback" />

      <ProbeDetails runner={runner} />

      <RunnerPathPanel
        runnerId={id}
        runner={runner}
        state={pathState}
        onAdd={onAddPath}
        onRemove={onRemovePath}
        onRetest={onRetestPath}
        onRefresh={onRefreshPath}
      />
    </article>
  )
}
