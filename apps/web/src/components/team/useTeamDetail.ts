// On-demand team detail loader for one exact (project, issue) scope.
// Callers mount it only where the rail/dialog/member detail is visible.
// It reads the collaboration report (which already embeds the shared
// runtime skeleton and issue usage details) and GET /api/status for the
// issue's Runner; each read is isolated, a refresh failure keeps previously
// verified data, and a scope switch makes every older response inert.
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { ApiError, apiGet } from '../../api/client'
import type { Item } from '../../api/types'
import { normalizeStatus } from '../ops/runtimeModel'
import type { ReplayReport } from '../replay/contracts'
import { parseReplayReport } from '../replay/parse'
import type {
  TeamDetailData,
  TeamNotice,
  TeamRunnerRef,
  TeamSurfaceScope,
} from './contracts'
import {
  buildTeamDetailData,
  collaborationRequestPath,
} from './teamModel'
import { runnerFromStatus } from './teamRunner'

export interface TeamDetailReturn {
  data?: TeamDetailData | null
  loading: boolean
  error?: string | null
  onRetry: () => void
}

interface DetailState {
  report: ReplayReport | null
  runner?: TeamRunnerRef
  runnerNotice?: TeamNotice
  error: string | null
  loading: boolean
}

interface DetailScope {
  key: string
  state: DetailState
  request?: symbol
}

type FetchResult = { ok: true; raw: unknown } | { ok: false; err: unknown }

const EMPTY_STATE: DetailState = {
  report: null,
  runner: undefined,
  runnerNotice: undefined,
  error: null,
  loading: false,
}

function errorText(err: unknown, fallback: string): string {
  // Only ApiError messages are locally built friendly wording; a foreign
  // Error could carry server internals and degrades to the generic phrase.
  return err instanceof ApiError ? err.message : fallback
}

async function readJson(path: string): Promise<FetchResult> {
  try {
    return { ok: true, raw: await apiGet<unknown>(path) }
  } catch (err) {
    return { ok: false, err }
  }
}

export function useTeamDetail({
  project,
  issue,
  item,
}: TeamSurfaceScope & { item?: Item }): TeamDetailReturn {
  const key = `${project}\u0000${issue}`
  const enabled = project.trim() !== '' && issue.trim() !== ''
  const freshState = (): DetailState => ({ ...EMPTY_STATE, loading: enabled })
  const [rendered, setRendered] = useState<{ key: string; state: DetailState }>(() => ({
    key,
    state: freshState(),
  }))
  const current =
    rendered.key === key ? rendered.state : freshState()
  const scopeRef = useRef<DetailScope | null>(null)

  const publish = useCallback((target: DetailScope, next: DetailState) => {
    target.state = next
    setRendered({ key: target.key, state: next })
  }, [])

  const load = useCallback(
    (target: DetailScope, projectArg: string, issueArg: string) => {
      if (target.request) return
      const request = Symbol()
      target.request = request
      const isCurrent = () =>
        scopeRef.current === target && target.request === request
      const path = collaborationRequestPath(projectArg, issueArg)
      publish(target, { ...target.state, loading: true, error: null })
      let remaining = 2
      const settle = () => {
        remaining--
        if (remaining === 0 && isCurrent()) target.request = undefined
      }

      // Both reads settle independently: a slow or failed /api/status never
      // blocks the collaboration/runtime facts, and the collaboration read
      // never blocks a verified Runner from appearing later.
      void readJson(path).then((collabResult) => {
        if (!isCurrent()) return
        const previous = target.state
        const next: DetailState = { ...previous, loading: false, error: null }
        if (collabResult.ok) {
          const parsed = parseReplayReport(collabResult.raw, projectArg, issueArg)
          if (parsed) {
            next.report = parsed
          } else {
            next.error = `协作记录数据异常（${projectArg} #${issueArg}，GET ${path}）：无法读取本次结果`
          }
        } else {
          const message = errorText(collabResult.err, '读取协作记录失败')
          next.error = `读取协作记录失败（${projectArg} #${issueArg}，GET ${path}）：${message}`
        }
        publish(target, next)
        settle()
      })

      void readJson('/api/status').then((statusResult) => {
        if (!isCurrent()) return
        const previous = target.state
        const next: DetailState = { ...previous }
        let runnerNotice: TeamNotice | undefined
        if (statusResult.ok) {
          const status = normalizeStatus(statusResult.raw)
          if (!status) {
            runnerNotice = {
              section: 'runner',
              message: '运行态数据格式异常（GET /api/status），暂时无法确认当前 Runner。',
              request: '/api/status',
            }
          } else {
            const derived = runnerFromStatus(status, projectArg, issueArg)
            runnerNotice = derived.notice
            if (derived.runner) {
              next.runner = derived.runner
            } else if (
              !derived.notice &&
              !status.incompleteLists?.teams &&
              !status.problems?.teams?.length
            ) {
              // A complete status read with no active team for this issue
              // clears an earlier Runner instead of keeping it current.
              next.runner = undefined
            }
          }
        } else {
          const message = errorText(statusResult.err, '读取 Runner 状态失败')
          runnerNotice = {
            section: 'runner',
            message: `读取 Runner 状态失败（GET /api/status）：${message}。${
              previous.runner ? '暂保留上次已核实的 Runner 结果。' : '当前 Runner 未知。'
            }`,
            request: '/api/status',
          }
        }
        next.runnerNotice = runnerNotice
        publish(target, next)
        settle()
      })
    },
    [publish],
  )

  useEffect(() => {
    const state = freshState()
    const target: DetailScope = { key, state }
    scopeRef.current = target
    setRendered({ key, state })
    if (enabled) void load(target, project, issue)
    return () => {
      if (scopeRef.current === target) scopeRef.current = null
      target.request = undefined
    }
    // freshState is a pure derivation of enabled; item changes never refetch.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key, enabled, project, issue, load])

  const data = useMemo<TeamDetailData | null>(() => {
    if (!current.report) return null
    return buildTeamDetailData({
      project,
      issue,
      item,
      report: current.report,
      runner: current.runner,
      runnerNotice: current.runnerNotice,
    })
  }, [project, issue, item, current.report, current.runner, current.runnerNotice])

  const onRetry = useCallback(() => {
    const target = scopeRef.current
    if (!enabled || !target || target.key !== key || target.request) return
    void load(target, project, issue)
  }, [enabled, key, load, project, issue])

  return {
    data,
    loading: current.loading,
    error: current.error,
    onRetry,
  }
}
