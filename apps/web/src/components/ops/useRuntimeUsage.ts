import { useCallback, useEffect, useRef, useState } from 'react'
import { fetchJsonNoStore, UsageRequestError } from './usageApi'
import { isCredentialSelection, type UsageRuntimeReportView } from './usageRuntimeContract'

interface RuntimeRead {
  report?: UsageRuntimeReportView
  error?: string
  denied?: boolean
  loading: boolean
}

function runtimeReport(raw: unknown): UsageRuntimeReportView {
  const report = raw as Partial<UsageRuntimeReportView> | null
  if (!report || typeof report.generated !== 'string' ||
    !Array.isArray(report.sources) || !report.sources.every((entry) => entry && typeof entry.name === 'string') ||
    !Array.isArray(report.runners) || !report.runners.every((node) => node && typeof node.id === 'string') ||
    !Array.isArray(report.teams) || !report.teams.every((team) => team && typeof team.project === 'string' &&
      typeof team.issue === 'string' && (team.members == null || Array.isArray(team.members))) ||
    !Array.isArray(report.executions) || !report.executions.every((entry) => entry && isCredentialSelection(entry.selection) &&
      (entry.attempts == null || (Array.isArray(entry.attempts) && entry.attempts.every(isCredentialSelection))))) {
    throw new UsageRequestError('服务返回了无法解析的运行数据')
  }
  return {
    generated: report.generated,
    sources: report.sources,
    runners: report.runners,
    teams: report.teams.map((team) => ({ ...team, members: team.members ?? [] })),
    executions: report.executions,
    gaps: report.gaps,
  }
}

export function useRuntimeUsage(history: boolean) {
  const [read, setRead] = useState<RuntimeRead>({ loading: true })
  const request = useRef<AbortController>()
  const refresh = useCallback(async () => {
    request.current?.abort()
    const controller = new AbortController()
    request.current = controller
    setRead((previous) => ({ ...previous, error: undefined, loading: true }))
    try {
      const raw = await fetchJsonNoStore(
        history ? '/api/usage/runtime?history=1' : '/api/usage/runtime',
        controller.signal,
      )
      if (controller.signal.aborted) return
      setRead({ report: runtimeReport(raw), loading: false })
    } catch (error) {
      if (controller.signal.aborted) return
      const denied = error instanceof UsageRequestError && (error.status === 401 || error.status === 403)
      setRead((previous) => ({
        report: denied ? undefined : previous.report,
        denied,
        error: denied
          ? '运行数据需要通过管理认证。可以继续使用「用量明细」。'
          : error instanceof UsageRequestError ? error.message : '读取运行数据失败',
        loading: false,
      }))
    }
  }, [history])

  useEffect(() => {
    void refresh()
    return () => request.current?.abort()
  }, [refresh])

  return { ...read, refresh }
}
