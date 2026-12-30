import {
  authText,
  isRuntimeMissing,
  observationText,
  pathKindLabel,
  pathObservationText,
  RUNTIME_MISSING_HINT,
  sandboxText,
} from './runnerManagementModel'
import { Badge } from './RuntimePresentation'
import type { RuntimeRunner } from './runtimeModel'

// Issue #1079/#1088: AI CLI probe details and sandbox self-check from the
// capability report. Missing/old-Runner fields stay explicitly unknown; an
// offline Runner never presents a removed capability snapshot as current.
export default function ProbeDetails({ runner }: { runner: RuntimeRunner }) {
  const caps = runner.capabilities
  const online = runner.online === true
  const tools = caps?.cli_tools
  const catalogs = caps?.model_catalog
  const localPaths = caps?.custom_paths

  if (!online) {
    return (
      <section data-testid="management-runner-probes" className="space-y-1.5 rounded-lg bg-surface p-2.5 text-xs">
        <h4 className="font-medium">AI CLI 探针明细与沙箱自检</h4>
        <p className="text-inkMuted">
          {runner.online === false
            ? 'Runner 当前离线：服务端不提供离线能力快照，CLI、认证、沙箱与模型能力保持未知（不代表当前可用）。'
            : 'Runner 联系状态未上报：无法确认当前 CLI 与沙箱能力，保持未知。'}
        </p>
        {caps && (tools !== undefined || catalogs !== undefined) && (
          <p className="text-inkMuted">仍带有历史能力记录，但不代表当前实时可用。</p>
        )}
      </section>
    )
  }

  return (
    <section data-testid="management-runner-probes" className="space-y-2 rounded-lg bg-surface p-2.5 text-xs">
      <h4 className="font-medium">AI CLI 探针明细与沙箱自检</h4>
      {tools === undefined ? (
        <p role="status" className="rounded-md bg-surfaceRaised px-2 py-1.5 text-inkMuted">
          AI CLI 探针未上报（旧版 Runner 或探针未完成）：CLI 可用性、认证、沙箱自检与模型清单均保持未知，不计入在线可用数量。
        </p>
      ) : tools.length === 0 ? (
        <p className="text-inkMuted">本次上报未包含任何 AI CLI 探针记录（已观测为空）。</p>
      ) : (
        <div className="space-y-1.5">
          {tools.map((tool) => {
            const catalog = catalogs?.find((entry) => entry.cli === tool.name)
            return (
              <div
                key={tool.name}
                data-testid={`cli-probe-${tool.name}`}
                className="rounded-md bg-surfaceRaised px-2 py-1.5"
              >
                <div className="flex flex-wrap items-center gap-1.5">
                  <strong className="font-mono">{tool.name}</strong>
                  <Badge tone={tool.state === 'available' ? 'ok' : tool.state === 'unavailable' ? 'off' : 'warn'}>
                    {observationText(tool)}
                  </Badge>
                  <span className="text-inkMuted">版本：{tool.version || '未上报'}</span>
                </div>
                <div className="mt-1 flex flex-wrap gap-x-3 gap-y-1 text-inkMuted">
                  <span>认证：{authText(tool.auth)}</span>
                  <span>沙箱自检：{sandboxText(tool.sandbox)}</span>
                </div>
                {(isRuntimeMissing(tool.reason) || isRuntimeMissing(tool.sandbox?.reason)) && (
                  <div data-testid={`cli-runtime-hint-${tool.name}`} className="mt-1 text-inkMuted">
                    {RUNTIME_MISSING_HINT}
                  </div>
                )}
                <div className="mt-1 text-inkMuted">
                  模型清单：
                  {catalogs === undefined || !catalog
                    ? '未知（未上报）'
                    : catalog.models.length
                      ? catalog.models.join('、')
                      : '无（已观测）'}
                </div>
              </div>
            )
          })}
        </div>
      )}
      {tools !== undefined && catalogs && catalogs.some((cat) => !tools.some((tool) => tool.name === cat.cli)) && (
        <div className="text-inkMuted">
          其他已上报模型清单：
          {catalogs
            .filter((cat) => !tools.some((tool) => tool.name === cat.cli))
            .map((cat) => `${cat.cli}：${cat.models.length ? cat.models.join('、') : '无（已观测）'}`)
            .join(' · ')}
        </div>
      )}
      {localPaths !== undefined && (
        <div className="border-t border-line pt-1.5">
          <div className="mb-1 font-medium text-inkMuted">本地预配路径探测（runner.json，路径本身不上报）</div>
          {localPaths.length === 0 ? (
            <p className="text-inkMuted">无（已观测）</p>
          ) : (
            <ul className="space-y-1">
              {localPaths.map((obs) => {
                const text = pathObservationText(obs)
                return (
                  <li key={`${obs.kind}:${obs.index}`} className="break-words">
                    {pathKindLabel(obs.kind)} #{obs.index}：{text.text}
                  </li>
                )
              })}
            </ul>
          )}
        </div>
      )}
    </section>
  )
}
