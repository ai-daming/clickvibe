import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { ApiError, apiDelete, apiGet, apiPut } from '../../api/client'
import type {
  IdentityModelView,
  RunnerPathConfigView,
  RunnerPathInputView,
  RunnerPathKind,
} from '../../api/types'
import { normalizeStatus, type RuntimeRunner } from './runtimeModel'
import {
  buildPathEntries,
  countOnlineCapable,
  formatModelSpec,
  matchModelOnRunner,
  normalizeModelsConfig,
  normalizeModelsConfigResult,
  normalizeRunnerPathConfig,
  normalizeRunnerPathWriteResult,
  onlineRunners,
  unknownOnlineCapabilityCount,
  hasRedactedEntry,
  type Feedback,
  type RunnerPathUiState,
} from './runnerManagementModel'

// Issue #1088: data/action layer of the Runner management view. All reads
// keep the last valid snapshot when a refresh fails; model/path writes only
// update saved state after a validated response and otherwise keep the
// previous valid state with a diagnosable failure.
function errorMessage(err: unknown): string {
  return err instanceof Error ? err.message : '未知错误'
}

function emptyPathState(): RunnerPathUiState {
  return {
    loading: false,
    loaded: false,
    error: null,
    stale: false,
    loadedAt: null,
    saving: false,
    writeError: null,
    feedback: null,
  }
}

export default function useRunnerManagement() {
  const [runners, setRunners] = useState<RuntimeRunner[] | null>(null)
  const [statusInfo, setStatusInfo] = useState({
    loading: true,
    loadedAt: null as string | null,
    error: null as string | null,
    stale: false,
    problems: [] as string[],
  })
  const [models, setModels] = useState<{
    global: IdentityModelView | null
    projects: Record<string, IdentityModelView>
    runners: Record<string, IdentityModelView>
  } | null>(null)
  const [modelsInfo, setModelsInfo] = useState({
    loading: true,
    loadedAt: null as string | null,
    error: null as string | null,
    stale: false,
    globalInvalid: false,
    invalidFields: [] as string[],
  })
  const [paths, setPaths] = useState<Record<string, RunnerPathUiState>>({})
  const [savingModels, setSavingModels] = useState<Record<string, boolean>>({})
  const [modelFeedback, setModelFeedback] = useState<Record<string, Feedback>>({})
  const [refreshing, setRefreshing] = useState(false)

  const mounted = useRef(true)
  const statusGen = useRef(0)
  const modelsGen = useRef(0)
  // Counts completed model writes (PUT/DELETE). A models read that started
  // before a write completed is older evidence and must not undo the saved
  // tier the write just recorded.
  const modelsWriteSeq = useRef(0)
  const pathGen = useRef<Record<string, number>>({})
  const pathWriteSeq = useRef<Record<string, number>>({})
  const runnersRef = useRef<RuntimeRunner[] | null>(null)
  const modelsRef = useRef<typeof models>(null)
  const pathsRef = useRef<Record<string, RunnerPathUiState>>({})
  const busyModels = useRef<Set<string>>(new Set())
  const busyPaths = useRef<Set<string>>(new Set())
  // Runners whose last full-replacement write ended with an UNKNOWN outcome
  // (transport failure or unparseable response): the server may or may not
  // have applied it, so the local view may be stale. Another full
  // replacement built from that view could silently drop changes the server
  // did apply. Such a write is blocked until one successful, non-overlapping
  // read of this Runner's path config (the authority) confirms the state.
  const pathsNeedingRefresh = useRef<Set<string>>(new Set())
  const refreshingRef = useRef(false)

  const updatePath = useCallback(
    (id: string, updater: (prev: RunnerPathUiState) => RunnerPathUiState) => {
      setPaths((prev) => {
        const next = { ...prev, [id]: updater(prev[id] ?? emptyPathState()) }
        pathsRef.current = next
        return next
      })
    },
    [],
  )

  const loadModels = useCallback(async () => {
    const mine = ++modelsGen.current
    // A read that starts after the most recent completed write is fresh
    // evidence; one that overlaps a write (the write completed while this
    // read was in flight) is older evidence and must not clobber the
    // optimistic tier the write saved.
    const writeSeqAtStart = modelsWriteSeq.current
    setModelsInfo((prev) => ({ ...prev, loading: true }))
    try {
      const raw = await apiGet<unknown>('/api/models/config')
      if (!mounted.current || mine !== modelsGen.current) return
      const parsed = normalizeModelsConfig(raw)
      if (!parsed) throw new Error('返回数据格式异常')
      if (modelsWriteSeq.current !== writeSeqAtStart && modelsRef.current) {
        // The read overlapped a completed save and cannot undo the saved
        // tier; keep the saved config and only clear the loading state.
        setModelsInfo((prev) => ({ ...prev, loading: false, error: null, stale: false }))
        return
      }
      modelsRef.current = parsed.config
      setModels(parsed.config)
      setModelsInfo({
        loading: false,
        loadedAt: new Date().toLocaleTimeString(),
        error: null,
        stale: false,
        globalInvalid: parsed.globalInvalid,
        invalidFields: parsed.invalidFields,
      })
    } catch (err) {
      if (!mounted.current || mine !== modelsGen.current) return
      const message = `模型配置读取失败（GET /api/models/config）：${errorMessage(err)}`
      setModelsInfo((prev) => ({
        ...prev,
        loading: false,
        error: message,
        stale: Boolean(modelsRef.current),
      }))
    }
  }, [])

  const loadPaths = useCallback(
    async (ids: string[]) => {
      if (!mounted.current) return
      await Promise.all(
        ids.map(async (id) => {
          const mine = (pathGen.current[id] ?? 0) + 1
          pathGen.current[id] = mine
          // A read that starts after the most recent completed write is
          // authoritative; one that overlaps a write (the write finished while
          // this read was in flight) is older evidence and must not clobber
          // the write's saved result at the same or lower revision.
          const writeSeqAtStart = pathWriteSeq.current[id] ?? 0
          updatePath(id, (prev) => ({ ...prev, loading: true }))
          try {
            const raw = await apiGet<unknown>(`/api/runners/paths/${encodeURIComponent(id)}`)
            if (!mounted.current || pathGen.current[id] !== mine) return
            const parsed = normalizeRunnerPathConfig(raw)
            if (!parsed || parsed.runner_id !== id) {
              throw new Error('返回数据格式异常（runner_id 不匹配或字段无效）')
            }
            updatePath(id, (prev) => {
              const loadedAt = new Date().toLocaleTimeString()
              const writtenDuringRead = (pathWriteSeq.current[id] ?? 0) !== writeSeqAtStart
              // A lower-revision read is older evidence and is ignored: it
              // must also never clear the unknown-write safety gate.
              if (prev.config && prev.config.revision > parsed.revision) {
                return { ...prev, loading: false, error: null, stale: false, loadedAt }
              }
              if (writtenDuringRead && prev.config && prev.config.revision >= parsed.revision) {
                return { ...prev, loading: false, error: null, stale: false, loadedAt }
              }
              // From here the read is accepted evidence. A completed,
              // non-overlapping read (started after the last completed write,
              // including an unknown-outcome one) is the authority on this
              // Runner's saved config: it resolves any earlier unknown write
              // outcome and the guidance it produced.
              if (!writtenDuringRead) pathsNeedingRefresh.current.delete(id)
              // Same revision, previously confirmed current, and a fresh
              // (non-overlapping, thus authoritative) read contradicts it —
              // either an explicit current=false report after a restart, or a
              // missing report (authoritative absence). History is kept but
              // the result is no longer presented as current. An overlapping
              // read started before a concurrent write — with or without a
              // report — is older evidence and is ignored.
              if (
                prev.config &&
                prev.config.revision === parsed.revision &&
                Boolean(prev.config.last_report?.current) &&
                !parsed.last_report?.current &&
                !writtenDuringRead
              ) {
                const nextConfig = parsed.last_report
                  ? parsed
                  : prev.config.last_report
                    ? { ...parsed, last_report: { ...prev.config.last_report, current: false } }
                    : parsed
                return {
                  ...prev,
                  config: nextConfig,
                  loading: false,
                  error: null,
                  stale: false,
                  loadedAt,
                }
              }
              return {
                ...prev,
                config: parsed,
                loading: false,
                loaded: true,
                error: null,
                stale: false,
                loadedAt,
                writeError: null,
              }
            })
          } catch (err) {
            if (!mounted.current || pathGen.current[id] !== mine) return
            const message = `路径配置读取失败（GET /api/runners/paths/${encodeURIComponent(id)}）：${errorMessage(err)}`
            updatePath(id, (prev) =>
              prev.config
                ? { ...prev, loading: false, loaded: true, error: message, stale: true }
                : { ...prev, loading: false, loaded: false, error: message, stale: false },
            )
          }
        }),
      )
    },
    [updatePath],
  )

  const loadStatus = useCallback(async () => {
    const mine = ++statusGen.current
    setStatusInfo((prev) => ({ ...prev, loading: true }))
    try {
      const raw = await apiGet<unknown>('/api/status')
      if (!mounted.current || mine !== statusGen.current) return
      const normalized = normalizeStatus(raw)
      if (!normalized) throw new Error('返回数据格式异常')
      runnersRef.current = normalized.runners
      setRunners(normalized.runners)
      setStatusInfo({
        loading: false,
        loadedAt: new Date().toLocaleTimeString(),
        error: null,
        stale: false,
        problems: normalized.problems?.runners ?? [],
      })
      await loadPaths(normalized.runners.map((runner) => runner.id))
    } catch (err) {
      if (!mounted.current || mine !== statusGen.current) return
      const message = `Runner 状态读取失败（GET /api/status）：${errorMessage(err)}`
      setStatusInfo((prev) => ({
        ...prev,
        loading: false,
        error: message,
        stale: Boolean(runnersRef.current),
      }))
    }
  }, [loadPaths])

  const refresh = useCallback(async () => {
    if (refreshingRef.current) return
    refreshingRef.current = true
    setRefreshing(true)
    try {
      await Promise.all([loadStatus(), loadModels()])
    } finally {
      refreshingRef.current = false
      if (mounted.current) setRefreshing(false)
    }
  }, [loadStatus, loadModels])

  useEffect(() => {
    mounted.current = true
    void refresh()
    return () => {
      mounted.current = false
      statusGen.current++
      modelsGen.current++
      for (const id of Object.keys(pathGen.current)) pathGen.current[id]++
    }
  }, [refresh])

  const submitPaths = useCallback(
    async (runnerId: string, inputs: RunnerPathInputView[]): Promise<boolean> => {
      if (busyPaths.current.has(runnerId)) return false
      const previous = pathsRef.current[runnerId]?.config
      if (!previous) return false
      // Unknown-outcome guard: until a successful authoritative read confirms
      // the server state, any full replacement built from the local view
      // could silently drop changes from the write with the unknown outcome.
      if (pathsNeedingRefresh.current.has(runnerId)) {
        updatePath(runnerId, (prev) => ({
          ...prev,
          writeError:
            '保存未执行：上一次保存的结果未知，页面显示的配置可能与服务端不一致。请先刷新读取该 Runner 的路径配置；刷新成功后才能再次保存。',
        }))
        return false
      }
      // Full-replacement guard: a `[redacted]` placeholder (returned by the
      // Server when a stored path must be withheld, or typed in manually) is
      // never a real path. Sending it back would overwrite the genuine stored
      // value, so the operation is refused locally with a clear diagnostic.
      if (hasRedactedEntry(inputs)) {
        updatePath(runnerId, (prev) => ({
          ...prev,
          writeError:
            '保存未执行：完整替换列表中包含已脱敏占位路径 [redacted]（其真实值被服务端隐藏或输入无效）。为避免用占位符覆盖真实路径，本次操作已拒绝；请刷新读取配置，仅调整不含 [redacted] 的条目后再保存。',
        }))
        return false
      }
      busyPaths.current.add(runnerId)
      updatePath(runnerId, (prev) => ({ ...prev, saving: true, writeError: null }))
      try {
        const raw = await apiPut<unknown>(
          `/api/runners/paths/${encodeURIComponent(runnerId)}`,
          { paths: inputs },
          true,
        )
        if (!mounted.current) return false
        const result = normalizeRunnerPathWriteResult(raw)
        if (!result || result.runner_id !== runnerId) {
          pathsNeedingRefresh.current.add(runnerId)
          // Unknown outcome: the server may have committed. Count the write
          // so reads that began before it are treated as overlapping and
          // cannot clear the safety gate above.
          pathWriteSeq.current[runnerId] = (pathWriteSeq.current[runnerId] ?? 0) + 1
          updatePath(runnerId, (prev) => ({
            ...prev,
            saving: false,
            writeError:
              'PUT /api/runners/paths 返回数据异常：保存结果未知，页面保留上次有效配置，请刷新确认。',
          }))
          return false
        }
        pathWriteSeq.current[runnerId] = (pathWriteSeq.current[runnerId] ?? 0) + 1
        const entries = buildPathEntries(inputs)
        const base = {
          runner_id: runnerId,
          online: previous.online,
          paths_support: previous.paths_support,
          revision: result.revision,
          paths: entries,
        }
        let nextConfig: RunnerPathConfigView
        if (result.status === 'probed') {
          nextConfig = { ...base }
          if (entries.length > 0 || (result.results && result.results.length > 0)) {
            nextConfig.last_report = {
              revision: result.revision,
              results: result.results ?? [],
              at: new Date().toISOString(),
              current: true,
            }
          }
        } else {
          nextConfig = { ...base }
          if (previous.last_report) {
            nextConfig.last_report = { ...previous.last_report, current: false }
          }
        }
        let feedback: Feedback
        if (result.status === 'probed') {
          const incomplete =
            entries.length > 0 &&
            (!result.results ||
              !entries.every((entry) =>
                result.results!.some((obs) => obs.kind === entry.kind && obs.index === entry.index),
              ))
          if (entries.length === 0) {
            feedback = {
              tone: 'ok',
              text: `已清除全部自定义路径（修订 ${result.revision}），服务端确认无需探测路径。`,
            }
          } else if (incomplete) {
            feedback = {
              tone: 'warn',
              text: `探测响应不完整（修订 ${result.revision}）：部分路径结果未返回，缺失项保持未知。`,
            }
          } else {
            feedback = {
              tone: 'ok',
              text: `探测完成（修订 ${result.revision}）：下方展示当前修订的探测结果。`,
            }
          }
        } else if (result.status === 'offline') {
          feedback = {
            tone: 'warn',
            text: `配置已保存（修订 ${result.revision}），但 Runner 当前离线，未执行重测：${
              result.diagnostic ?? '待 Runner 上线后通过路径心跳下发并探测'
            }`,
          }
        } else if (result.status === 'timeout') {
          feedback = {
            tone: 'warn',
            text: `配置已保存（修订 ${result.revision}），但重测超时：${
              result.diagnostic ?? '未在等待窗口内收到匹配修订的重测结果'
            }`,
          }
        } else {
          feedback = {
            tone: 'warn',
            text: `配置已保存（修订 ${result.revision}），等待已取消：${
              result.diagnostic ?? '结果以后续路径心跳上报为准'
            }`,
          }
        }
        updatePath(runnerId, (prev) => ({
          ...prev,
          config: nextConfig,
          loading: false,
          loaded: true,
          error: null,
          stale: false,
          loadedAt: new Date().toLocaleTimeString(),
          saving: false,
          writeError: null,
          feedback,
        }))
        return true
      } catch (err) {
        if (!mounted.current) return false
        let message: string
        if (err instanceof ApiError) {
          if (err.status === 0 || err.status >= 500) {
            pathsNeedingRefresh.current.add(runnerId)
            // Unknown outcome: a transport failure or 5xx (the server could
            // have committed before failing). Count the write so reads that
            // began before it are treated as overlapping and cannot clear
            // the safety gate above.
            pathWriteSeq.current[runnerId] = (pathWriteSeq.current[runnerId] ?? 0) + 1
            message = `保存/重测结果未知：${err.message}。页面保留上次有效配置与探测结果，请刷新确认后再决定是否重试。`
          } else if (err.status === 422) {
            message = `路径保存被拒绝：${err.detail ?? err.message}。配置未修改，保留上次有效状态。`
          } else {
            message = `路径保存失败：${err.detail ?? err.message}。配置未修改，保留上次有效状态。`
          }
        } else {
          message = `路径保存失败：${errorMessage(err)}。配置未修改，保留上次有效状态。`
        }
        updatePath(runnerId, (prev) => ({ ...prev, saving: false, writeError: message }))
        return false
      } finally {
        busyPaths.current.delete(runnerId)
        if (mounted.current) {
          updatePath(runnerId, (prev) => (prev.saving ? { ...prev, saving: false } : prev))
        }
      }
    },
    [updatePath],
  )

  const saveModel = useCallback(
    async (
      scope: string,
      runnerId: string | null,
      model: IdentityModelView | null,
      clear: boolean,
    ): Promise<boolean> => {
      if (busyModels.current.has(scope)) return false
      busyModels.current.add(scope)
      setSavingModels((prev) => ({ ...prev, [scope]: true }))
      const target = runnerId
        ? `/api/models/config/runner/${encodeURIComponent(runnerId)}`
        : '/api/models/config/global'
      try {
        const raw = clear
          ? await apiDelete<unknown>(target, true)
          : await apiPut<unknown>(target, { model }, true)
        if (!mounted.current) return false
        const result = normalizeModelsConfigResult(raw)
        if (!result || !result.ok) {
          setModelFeedback((prev) => ({
            ...prev,
            [scope]: {
              tone: 'off',
              text: '保存响应数据异常：结果未知，页面保留上次有效模型配置，请刷新确认。',
            },
          }))
          return false
        }
        modelsWriteSeq.current += 1
        const matchedText = result.matched_runners.length
          ? `匹配在线 Runner：${result.matched_runners.join('、')}`
          : '当前没有匹配的在线 Runner'
        const current = modelsRef.current
        if (current) {
          let updated = current
          if (runnerId) {
            const nextRunners = { ...current.runners }
            if (clear) delete nextRunners[runnerId]
            else if (model) nextRunners[runnerId] = model
            updated = { ...current, runners: nextRunners }
          } else {
            updated = { ...current, global: clear ? null : model }
          }
          modelsRef.current = updated
          setModels(updated)
        }
        const feedback: Feedback = {
          tone: 'ok',
          text: clear
            ? runnerId
              ? `已清除 Runner ${runnerId} 的默认模型；${matchedText}`
              : `已清除全局兜底模型；${matchedText}`
            : runnerId
              ? `已保存 Runner ${runnerId} 的默认模型（${formatModelSpec(model)}）；${matchedText}`
              : `已保存全局兜底模型（${formatModelSpec(model)}）；${matchedText}`,
        }
        setModelFeedback((prev) => ({ ...prev, [scope]: feedback }))
        return true
      } catch (err) {
        if (!mounted.current) return false
        let text: string
        const issues = err instanceof ApiError ? err.runnerIssues : undefined
        if (err instanceof ApiError) {
          if (err.status === 0) {
            text = `保存结果未知：${err.message}。页面保留上次有效模型配置，请刷新确认后再决定是否重试。`
          } else if (err.status === 422) {
            text = `保存被拒绝（能力校验未通过）：${
              err.detail ?? '没有在线 Runner 满足该模型配置'
            }。页面保留上次有效模型配置。`
          } else {
            text = `保存失败：${err.detail ?? err.message}。页面保留上次有效模型配置。`
          }
        } else {
          text = `保存失败：${errorMessage(err)}。页面保留上次有效模型配置。`
        }
        setModelFeedback((prev) => ({ ...prev, [scope]: { tone: 'off', text, issues } }))
        return false
      } finally {
        busyModels.current.delete(scope)
        if (mounted.current) {
          setSavingModels((prev) => {
            if (!prev[scope]) return prev
            const next = { ...prev }
            delete next[scope]
            return next
          })
        }
      }
    },
    [],
  )

  const runnerList = useMemo(() => runners ?? [], [runners])
  const online = useMemo(() => onlineRunners(runnerList), [runnerList])
  const unknownOnline = useMemo(() => unknownOnlineCapabilityCount(runnerList), [runnerList])
  const globalModel = models?.global ?? null

  const globalMismatch = useMemo(() => {
    if (!models || !globalModel || modelsInfo.globalInvalid) return null
    const count = countOnlineCapable(runnerList, globalModel)
    const items = online
      .map((runner) => ({ runner, match: matchModelOnRunner(runner, globalModel) }))
      .filter(({ match }) => match.state !== 'available')
      .map(({ runner, match }) => ({
        key: runner.id,
        text: `${runner.name ? `${runner.name}（${runner.id}）` : runner.id}：${match.reason}`,
      }))
    return { available: count.available, online: count.online, items }
  }, [models, globalModel, modelsInfo.globalInvalid, runnerList, online])


  const addPath = useCallback(
    (runnerId: string, kind: RunnerPathKind, path: string): Promise<boolean> => {
      const current = pathsRef.current[runnerId]?.config
      if (!current) return Promise.resolve(false)
      const inputs: RunnerPathInputView[] = [
        ...current.paths.map((entry) => ({ kind: entry.kind, path: entry.path })),
        { kind, path: path.trim() },
      ]
      return submitPaths(runnerId, inputs)
    },
    [submitPaths],
  )

  const removePath = useCallback(
    (runnerId: string, kind: RunnerPathKind, index: number): Promise<boolean> => {
      const current = pathsRef.current[runnerId]?.config
      if (!current) return Promise.resolve(false)
      return submitPaths(
        runnerId,
        current.paths
          .filter((entry) => !(entry.kind === kind && entry.index === index))
          .map((entry) => ({ kind: entry.kind, path: entry.path })),
      )
    },
    [submitPaths],
  )

  const retestPath = useCallback(
    (runnerId: string): Promise<boolean> => {
      const current = pathsRef.current[runnerId]?.config
      if (!current) return Promise.resolve(false)
      return submitPaths(
        runnerId,
        current.paths.map((entry) => ({ kind: entry.kind, path: entry.path })),
      )
    },
    [submitPaths],
  )

  const refreshPath = useCallback((runnerId: string) => {
    void loadPaths([runnerId])
  }, [loadPaths])

  return {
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
  }
}
