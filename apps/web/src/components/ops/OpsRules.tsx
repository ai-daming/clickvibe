import { useCallback, useEffect, useRef, useState } from 'react'
import { RefreshCw } from 'lucide-react'
import { apiGet } from '../../api/client'
import type { Item, ProjectStatusView } from '../../api/types'
import ProjectDeliveryPreview from '../ProjectDeliveryPreview'
import ProjectRules from '../ProjectRules'
import { ProjectIdentity, projectReadNotices, type ProjectReadState } from '../projectIdentity'
import type { OpsViewProps } from './contracts'
import {
  formatModelPreference,
  parseModelsConfig,
  selectDeliveryCandidate,
  type ModelsConfigSummary,
} from './projectManagementModel'
import { normalizeStatus } from './runtimeModel'

// Issue #1081 follow-up + #1088: the project rules view was reachable only
// through the workbench project configuration page; this subview surfaces
// the SAME real workflows under 系统与管理 → 项目管理与规则:
//   - the runtime-owned ProjectRules component over GET /api/status;
//   - the existing delivery-preview workflow over a real candidate
//     (GET /api/items), with the same pre-enrollment exclusion (#974);
//   - the #1082 model-configuration read (GET /api/models/config), linked to
//     the dedicated Runner probe/path/model tab rather than duplicating its
//     editor.
//
// What the Server actually exposes is shown honestly: the console has no
// write route for project delivery rules, Checks, hosting or enrollment
// markers (those live in server.json / the import flow). The page never
// invents a toggle or a Checks value, and a failed read never keeps a
// previous rule conclusion on display.

interface ModelsReadState {
  project: string
  loading: boolean
  loaded: boolean
  error: string
  view: ModelsConfigSummary | null
}

interface ItemsReadState {
  project: string
  loading: boolean
  loaded: boolean
  error: string
  items: Item[]
}

export default function OpsRules({ projects, project, onProjectChange, onSubviewChange }: OpsViewProps) {
  // The whole successful /api/status response is kept and the selected
  // project's entry is derived at render time (the same shape the workbench
  // useProjectScope reader uses). A pending, failed or out-of-order read
  // therefore never shows one project the other project's rules or fallback
  // identity — OpsArea keeps this view mounted across selections.
  const [infos, setInfos] = useState<ProjectStatusView[]>([])
  const [read, setRead] = useState<ProjectReadState>({ loading: true, loaded: false, error: '', returned: [] })
  const gen = useRef(0)
  // Issue #1088: refresh also re-reads the auxiliary project-management
  // facts (fallback model tiers and candidate list). Their failures stay
  // local to their own cards and never erase the effective rules above.
  const [auxNonce, setAuxNonce] = useState(0)
  const [models, setModels] = useState<ModelsReadState>({
    project: '',
    loading: false,
    loaded: false,
    error: '',
    view: null,
  })
  const [itemsState, setItemsState] = useState<ItemsReadState>({
    project: '',
    loading: false,
    loaded: false,
    error: '',
    items: [],
  })
  const modelGen = useRef(0)
  const itemsGen = useRef(0)

  const load = useCallback(() => {
    const mine = ++gen.current
    // A fresh read starts with an empty range: the previous response's
    // project names must not mark a project as already returned while this
    // read is still pending.
    setRead({ loading: true, loaded: false, error: '', returned: [] })
    apiGet<unknown>('/api/status')
      .then((raw) => {
        if (mine !== gen.current) return
        const status = normalizeStatus(raw)
        if (!status) {
          setRead({ loading: false, loaded: true, error: 'GET /api/status 项目资料数据异常', returned: [] })
          return
        }
        setInfos(status.projects)
        setRead({ loading: false, loaded: true, error: '', returned: status.projects.map((p) => p.name) })
      })
      .catch((err) => {
        if (mine !== gen.current) return
        setRead({ loading: false, loaded: true, error: err instanceof Error ? err.message : '读取项目失败', returned: [] })
      })
  }, [])

  useEffect(() => {
    void load()
    return () => {
      gen.current++
    }
  }, [load, project])

  useEffect(() => {
    const mine = ++modelGen.current
    if (!project) {
      setModels({ project: '', loading: false, loaded: false, error: '', view: null })
      return () => {
        modelGen.current++
      }
    }
    setModels((prev) =>
      prev.project === project
        ? { ...prev, loading: true, error: '' }
        : { project, loading: true, loaded: false, error: '', view: null },
    )
    apiGet<unknown>('/api/models/config')
      .then((raw) => {
        if (mine !== modelGen.current) return
        const view = parseModelsConfig(raw)
        if (!view) {
          setModels({
            project,
            loading: false,
            loaded: true,
            error: 'GET /api/models/config 模型配置资料格式异常',
            view: null,
          })
          return
        }
        setModels({ project, loading: false, loaded: true, error: '', view })
      })
      .catch((err) => {
        if (mine !== modelGen.current) return
        setModels({
          project,
          loading: false,
          loaded: true,
          error: err instanceof Error ? err.message : '读取模型配置失败',
          view: null,
        })
      })
    return () => {
      modelGen.current++
    }
  }, [project, auxNonce])

  useEffect(() => {
    const mine = ++itemsGen.current
    if (!project) {
      setItemsState({ project: '', loading: false, loaded: false, error: '', items: [] })
      return () => {
        itemsGen.current++
      }
    }
    setItemsState((prev) =>
      prev.project === project
        ? { ...prev, loading: true, error: '' }
        : { project, loading: true, loaded: false, error: '', items: [] },
    )
    apiGet<{ items?: unknown }>(`/api/items?project=${encodeURIComponent(project)}`)
      .then((data) => {
        if (mine !== itemsGen.current) return
        if (!data || !Array.isArray(data.items)) {
          setItemsState({
            project,
            loading: false,
            loaded: true,
            error: 'GET /api/items 响应缺少有效的 items 数组',
            items: [],
          })
          return
        }
        const items = data.items.filter(
          (item): item is Item => typeof item === 'object' && item !== null,
        )
        setItemsState({ project, loading: false, loaded: true, error: '', items })
      })
      .catch((err) => {
        if (mine !== itemsGen.current) return
        setItemsState({
          project,
          loading: false,
          loaded: true,
          error: err instanceof Error ? err.message : '读取候选工单失败',
          items: [],
        })
      })
    return () => {
      itemsGen.current++
    }
  }, [project, auxNonce])

  const refresh = () => {
    void load()
    setAuxNonce((n) => n + 1)
  }

  const info = infos.find((p) => p.name === project)
  const notices = projectReadNotices(project, info, read, 'config')
  const historicalOnly = Boolean(read.error) || (read.loaded && !read.returned.includes(project))
  const modelsForProject = models.project === project ? models : null
  const itemsForProject = itemsState.project === project ? itemsState : null
  const projectModel = modelsForProject?.view?.projects[project]
  const malformedProjectModel = modelsForProject?.view?.malformed.includes(`项目 ${project}`) ?? false
  const candidate = itemsForProject && !itemsForProject.error
    ? selectDeliveryCandidate(itemsForProject.items)
    : undefined

  return (
    <section aria-label="项目管理与规则" data-testid="ops-rules" className="space-y-4">
      <div className="flex flex-wrap items-center gap-2">
        <h2 className="text-base font-semibold">项目管理与规则</h2>
        <label className="flex min-w-0 max-w-full items-center gap-1 text-xs text-inkMuted">
          <span className="shrink-0">项目</span>
          <select
            aria-label="系统项目筛选"
            value={project}
            onChange={(event) => onProjectChange(event.target.value)}
            className="min-w-0 rounded-lg border border-line bg-surfaceRaised px-2 py-1 text-sm text-ink"
          >
            <option value="">全部项目</option>
            {projects.map((name) => <option key={name} value={name}>{name}</option>)}
          </select>
        </label>
        <button
          type="button"
          onClick={refresh}
          aria-busy={read.loading}
          aria-label="刷新项目规则"
          className="ml-auto flex cursor-pointer items-center gap-1.5 rounded-lg border border-line px-3 py-1.5 text-sm hover:bg-surface"
        >
          <RefreshCw size={14} /> {read.loading ? '读取中…' : '刷新'}
        </button>
      </div>
      {!project && (
        <p className="text-sm text-inkMuted">请先在上方选择一个项目，再查看其生效交付规则。</p>
      )}
      {project && read.loading && !read.loaded && !info && (
        <p role="status" className="text-sm text-inkMuted">正在读取项目资料（/api/status）…</p>
      )}
      {project && notices.length > 0 && (
        <div
          role="alert"
          data-testid="ops-rules-notice"
          className="space-y-1 rounded-lg border border-line bg-surfaceRaised px-3 py-2 text-sm"
        >
          {notices.map((notice) => (
            <p key={notice}>{notice}</p>
          ))}
        </div>
      )}
      {project && info && !historicalOnly && (
        <>
          <div
            data-testid="ops-project-capabilities"
            className="space-y-2 rounded-xl border border-line bg-surfaceRaised p-4 text-xs"
          >
            <h3 className="text-sm font-semibold">项目托管与接入状态</h3>
            <dl className="grid grid-cols-1 gap-2 sm:grid-cols-2">
              <div>
                <dt className="text-inkMuted">托管状态</dt>
                <dd data-testid="ops-project-hosting" className="mt-0.5 break-words font-medium text-ink">
                  {projects.includes(project)
                    ? `已配置托管（/api/projects 返回项目 ${project}）`
                    : `当前项目列表未返回 ${project}（/api/projects），托管状态以服务端配置为准`}
                </dd>
              </div>
              <div>
                <dt className="text-inkMuted">接入类型 / 目标分支</dt>
                <dd className="mt-0.5 break-words font-medium text-ink">
                  {info.kind || '未上报'} · {info.base || '目标分支未返回'}
                </dd>
              </div>
            </dl>
            <p data-testid="ops-project-checks" className="break-words leading-5 text-inkMuted">
              项目检查命令（Checks）：当前 /api/status 不返回 projects[].checks，控制台无法展示或核对实际配置；请在 server.json 的 projects[].checks 维护，重启 Server 后生效。
            </p>
            <p data-testid="ops-project-enrollment" className="break-words leading-5 text-inkMuted">
              接入边界（enrollment）与接管标签由 Server 管理；历史工单按已核实的接入边界在工作台项目列表过滤（pre_enrollment），本页不展示或修改接入标记，也不绕过该过滤。
            </p>
          </div>

          <ProjectRules project={info} />

          <section
            aria-label="项目兜底模型"
            data-testid="ops-project-model"
            className="space-y-2 rounded-xl border border-line bg-surfaceRaised p-4 text-xs"
          >
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h3 className="text-sm font-semibold">项目兜底模型</h3>
              {onSubviewChange && (
                <button
                  type="button"
                  data-testid="ops-project-fallback-link"
                  onClick={() => onSubviewChange('runner-config')}
                  className="cursor-pointer rounded-lg border border-line px-3 py-1 text-xs hover:bg-surface"
                >
                  前往全局兜底模型入口（Runner 探针与路径配置）→
                </button>
              )}
            </div>
            {!modelsForProject || (modelsForProject.loading && !modelsForProject.loaded) ? (
              <p role="status" className="text-inkMuted">正在读取模型配置（/api/models/config）…</p>
            ) : modelsForProject.error ? (
              <p data-testid="ops-project-model-note" className="break-words leading-5 text-inkMuted">
                项目兜底模型读取失败（读取范围：GET /api/models/config）：{modelsForProject.error}；不影响上方生效规则的展示。
              </p>
            ) : malformedProjectModel ? (
              <p data-testid="ops-project-model-note" className="break-words leading-5 text-inkMuted">
                项目 {project} 的兜底模型资料格式异常，无法确认当前值；请前往兜底模型入口重新核对。
              </p>
            ) : projectModel ? (
              <p data-testid="ops-project-model-value" className="break-words font-medium text-ink">
                项目兜底：{formatModelPreference(projectModel)}
              </p>
            ) : (
              <p data-testid="ops-project-model-value" className="break-words text-inkMuted">
                项目未单独设置兜底模型，沿用 Runner 级与全局兜底。
              </p>
            )}
            {modelsForProject?.view?.global && (
              <p data-testid="ops-project-global-model" className="break-words text-inkMuted">
                全局兜底：{formatModelPreference(modelsForProject.view.global)}
              </p>
            )}
            <p data-testid="ops-project-model-edit-hint" className="break-words leading-5 text-inkMuted">
              项目兜底模型在「团队与规范」的项目编辑中调整（当前项目：{project}）。
            </p>
            <p className="break-words leading-5 text-inkMuted">
              全局与 Runner 默认模型在「Runner 探针与路径配置」中按「先选 CLI → 再选模型」管理，保存时由 Server 做能力校验。
            </p>
          </section>

          {itemsForProject?.loading && !itemsForProject.loaded && (
            <p role="status" className="text-sm text-inkMuted">正在读取候选工单（/api/items）…</p>
          )}
          {itemsForProject?.error && (
            <p data-testid="ops-project-items-note" className="break-words text-xs text-inkMuted">
              候选工单读取失败（读取范围：GET /api/items）：{itemsForProject.error}；未显示候选试算，实际生效规则以上方为准。
            </p>
          )}
          <ProjectDeliveryPreview project={project} candidate={candidate} />

          <div
            data-testid="ops-project-guidance"
            className="space-y-1 rounded-xl border border-line bg-surfaceRaised p-4 text-xs text-inkMuted"
          >
            <h3 className="text-sm font-semibold text-ink">项目交付、审批与检查规则的管理方式</h3>
            <p className="break-words leading-5">
              当前版本控制台没有可安全写入并回读项目交付规则、Checks 或接入配置的接口；请编辑 server.json 中 projects[] 的相应字段并重启 Server，然后回到本页刷新核对：
            </p>
            <ul className="list-disc space-y-1 pl-5 leading-5">
              <li><code>manual</code>、<code>protected_branches</code>、<code>protected_paths</code>、<code>require_spec</code>：人工审批与交付规则；</li>
              <li><code>checks</code>：项目检查命令，由领取任务的 Runner 在候选上执行；</li>
              <li><code>kind</code>、<code>repo</code>、<code>path</code>、<code>base</code>、<code>required_label</code>、<code>all_new_issues</code>：托管仓库与接管/接入范围。</li>
            </ul>
            <p className="break-words leading-5">
              修改配置不会代替人工批准或绕开独立评审、托管检查与合入条件；已开始的交付按 Server 当前规则核对，不沿用本页的旧结论。
            </p>
          </div>
        </>
      )}
      {project && historicalOnly && (
        <div data-testid="ops-rules-known" className="rounded-xl border border-line bg-surfaceRaised p-4">
          <h3 className="mb-2 text-base font-semibold">已知项目信息</h3>
          <ProjectIdentity project={project} info={info} read={read} variant="inline" testId="ops-rules-identity" />
          <p className="mt-3 text-xs text-inkMuted">
            已核实范围：项目列表来自 /api/projects；已知仓库与目标分支来自 /api/status
            的成功返回。交付规则仅按本次成功返回的资料展示，未返回或读取失败时不沿用上次结论，也不做推测。
          </p>
        </div>
      )}
    </section>
  )
}
