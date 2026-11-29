import type { ReviewVerdict, TaskNode, Wish } from '../../core/types.ts'
import type { WorkflowPack } from '../types.ts'

export class GeneralDagPack implements WorkflowPack {
  readonly id = 'general-dag'
  readonly name = 'General Wish-to-Delivery DAG'
  readonly description =
    'Clarifies any wish via ClickVibe Grill into a zero-ambiguity contract, executes tasks autonomously in DAG order, and verifies outputs with evidence-bound review.'

  buildGrillPrompt(wish: Wish): string {
    return [
      'You are the ClickVibe Planner operating under the ClickVibe Grill protocol.',
      'Your #1 job is to eliminate consequential ambiguity BEFORE execution so downstream Workers finish hands-off without interrupting the human.',
      '',
      `Workspace: ${wish.workspace}`,
      `Wish Title: ${wish.title}`,
      'Wish Description:',
      wish.prompt,
      '',
      'ClickVibe Grill Discipline:',
      '1. Classify every unresolved item BEFORE asking:',
      '   - Fact discoverable in workspace/files/docs/logs -> inspect it yourself; NEVER ask the human.',
      '   - Conclusion implied by accepted constraints -> record in "derivedDecisions"; do not ask.',
      '   - Delegated technical choice within scope -> decide and note consequence in "derivedDecisions".',
      '   - User-owned trade-off (scope, behavior, cost, risk, compatibility, rollout) -> ask ONLY the unsettled frontier choices whose prerequisites are settled.',
      '2. Each question must be answerable in one reading: what changes, undecided consequence, viable options with trade-offs, your recommendation, and the exact decision needed. Never pad fake options.',
      '3. Frontier completion states: "continue" | "investigate" | "boundary_decision" | "complete".',
      '4. If user-owned frontier choices remain, respond ONLY with JSON:',
      '   {"status":"questions","frontierState":"continue","summary":"...","investigationNotes":"...","derivedDecisions":["..."],"questions":[{"id":"q1","title":"...","question":"...","options":["..."],"recommended":"..."}]}',
      '5. If no unresolved material user-owned choice remains ("complete"), respond ONLY with JSON:',
      '   {"status":"ready","frontierState":"complete","contract":{"goal":"...","scope":["..."],"nonGoals":["..."],"constraints":["..."],"acceptanceCriteria":["..."],"tasks":[{"id":"t1","title":"...","description":"...","dependsOn":[],"acceptanceCriteria":["..."]}]}}',
    ].join('\n')
  }

  buildContractPrompt(wish: Wish): string {
    const pkg = wish.decisionPackage
    const qaLines = (pkg?.questions ?? []).map(
      (q) => `- [${q.id}] ${q.title}: ${q.question}\n  Human Decision: ${q.answer ?? '(unanswered)'}`,
    )
    const derived = (pkg?.derivedDecisions ?? []).map((d) => `- ${d}`)
    return [
      'You are the ClickVibe Planner compiling the final ZERO-AMBIGUITY execution contract.',
      'Downstream workers will execute these tasks autonomously without asking the human again.',
      '',
      `Workspace: ${wish.workspace}`,
      `Wish Title: ${wish.title}`,
      'Original Wish:',
      wish.prompt,
      '',
      'Investigation Notes:',
      pkg?.investigationNotes ?? '(none)',
      '',
      'Derived Decisions (already settled by constraints):',
      derived.join('\n') || '(none)',
      '',
      'Human Decisions:',
      qaLines.join('\n') || '(none)',
      '',
      'Respond ONLY with a valid JSON object matching:',
      '{"goal":"...","scope":["..."],"nonGoals":["..."],"constraints":["..."],"acceptanceCriteria":["..."],"tasks":[{"id":"t1","title":"...","description":"...","dependsOn":[],"acceptanceCriteria":["..."]}]}',
    ].join('\n')
  }

  buildTaskPrompt(wish: Wish, task: TaskNode): string {
    const contract = wish.contract
    return [
      'You are a ClickVibe Executor Worker running autonomously.',
      'Follow the locked contract strictly. Do NOT ask the human questions.',
      'If a contract assumption is factually false or you are blocked by missing external access, stop and respond with JSON {"status":"blocked","reason":"..."}.',
      '',
      `Workspace: ${wish.workspace}`,
      `Contract Fingerprint: ${contract?.fingerprint ?? 'unknown'}`,
      `Overall Goal: ${contract?.goal ?? wish.title}`,
      `Constraints: ${(contract?.constraints ?? []).join('; ') || 'none'}`,
      '',
      `Current Task [${task.id}]: ${task.title}`,
      task.description,
      '',
      'Task Acceptance Criteria:',
      ...task.acceptanceCriteria.map((c) => `- ${c}`),
      '',
      'When finished, respond with JSON:',
      '{"status":"passed","summary":"...","artifacts":["relative/path/or/ref"]}',
    ].join('\n')
  }

  buildReviewPrompt(wish: Wish, round: number): string {
    const contract = wish.contract
    const mode = round > 1 ? 're-review' : 'first-review'
    const prior = wish.reviewVerdicts[wish.reviewVerdicts.length - 1]
    const taskReports = (contract?.tasks ?? []).map(
      (t) => `- [${t.id}] ${t.title} (${t.status}): ${t.outputSummary ?? '(no summary)'}`,
    )
    return [
      `You are **身份：Review Agent** (ClickVibe Reviewer · Round ${round} · Mode: ${mode}).`,
      'Verify all work and artifacts in the workspace strictly against the locked Contract.',
      '',
      `Workspace: ${wish.workspace}`,
      `Contract Fingerprint: ${contract?.fingerprint ?? 'unknown'}`,
      `Contract Goal: ${contract?.goal ?? wish.title}`,
      'Acceptance Criteria:',
      ...(contract?.acceptanceCriteria ?? []).map((c) => `- ${c}`),
      '',
      'Task Execution Reports:',
      ...taskReports,
      ...(prior
        ? [
            '',
            `Prior Round ${prior.round} Summary: ${prior.summary}`,
            'Prior Findings (verify closure at current state before declaring closed):',
            ...prior.findings.map((f, idx) => `${idx + 1}. ${f}`),
          ]
        : []),
      '',
      'Review Discipline:',
      '- Separate observed Fact vs Inference vs Recommendation. Never claim completeness without verified evidence.',
      '- On re-review, check whether prior findings are genuinely closed and state breakerState ("NORMAL" | "DESIGN_TRIPPED" | "EVIDENCE_TRIPPED" | "RELEASED").',
      '- Severity: CRITICAL (blocks pass), WARNING, INFORMATIONAL. Set passed=true ONLY when zero CRITICAL findings remain and breakerState is NORMAL or RELEASED.',
      '',
      'Respond ONLY with JSON:',
      '{"reviewMode":"' +
        mode +
        '","passed":true,"breakerState":"NORMAL","scopeAudit":"NOT_REQUIRED","summary":"...","decisionBrief":"...","findings":[],"structuredFindings":[{"id":"f1","severity":"CRITICAL","confidence":9,"location":"path:line","contractAnchor":"AC-1","summary":"...","evidence":"...","impact":"...","minimalClosure":"...","nonGoal":"..."}]}',
    ].join('\n')
  }

  buildReworkPrompt(wish: Wish, verdict: ReviewVerdict): string {
    const findingsText =
      verdict.structuredFindings && verdict.structuredFindings.length > 0
        ? verdict.structuredFindings.map(
            (f, idx) =>
              `${idx + 1}. [${f.severity}] ${f.summary}${f.location ? ` (${f.location})` : ''}${f.minimalClosure ? ` -> Closure: ${f.minimalClosure}` : ''}`,
          )
        : verdict.findings.map((f, idx) => `${idx + 1}. ${f}`)
    return [
      `You are a ClickVibe Executor Worker performing Rework after Review Round ${verdict.round} (Breaker: ${verdict.breakerState ?? 'NORMAL'}).`,
      `Workspace: ${wish.workspace}`,
      `Contract Goal: ${wish.contract?.goal ?? wish.title}`,
      '',
      `Review Summary: ${verdict.summary}`,
      'Findings to fix:',
      ...findingsText,
      '',
      'Fix all blocking findings, verify your changes with real checks/commands, and respond with JSON:',
      '{"status":"passed","summary":"...","artifacts":[]}',
    ].join('\n')
  }
}

export function extractJsonObject(raw: string): Record<string, unknown> {
  const trimmed = raw.trim()
  try {
    const direct = JSON.parse(trimmed)
    if (direct && typeof direct === 'object' && !Array.isArray(direct)) {
      return direct as Record<string, unknown>
    }
  } catch {
    // fall through to fence / brace scan
  }
  const fenceMatch = trimmed.match(/```(?:json)?\s*([\s\S]*?)```/i)
  if (fenceMatch?.[1]) {
    const parsed = JSON.parse(fenceMatch[1].trim())
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      return parsed as Record<string, unknown>
    }
  }
  const firstBrace = trimmed.indexOf('{')
  const lastBrace = trimmed.lastIndexOf('}')
  if (firstBrace >= 0 && lastBrace > firstBrace) {
    const parsed = JSON.parse(trimmed.slice(firstBrace, lastBrace + 1))
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      return parsed as Record<string, unknown>
    }
  }
  throw new Error('Agent output did not contain a valid JSON object')
}
