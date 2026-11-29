import os from 'node:os'
import path from 'node:path'
import type { ReviewVerdict, TaskNode, Wish } from '../../core/types.ts'
import { GeneralDagPack } from '../general-dag/index.ts'
import type { WorkflowPack } from '../types.ts'

export class SoftwareDeliveryPack implements WorkflowPack {
  readonly id = 'software-delivery'
  readonly name = 'Software Delivery (Grill + PR Analyze)'
  readonly description =
    'Engineering delivery pack powered by ClickVibe Grill (frontier trade-off clarification) and ClickVibe PR Analyze (exact-HEAD 5-pass review, closure ledger, and circuit breaker).'

  private readonly base = new GeneralDagPack()
  private readonly reportDir: string

  constructor(reportDir?: string) {
    this.reportDir = reportDir ?? path.join(os.homedir(), '.clickvibe', 'pr-reports')
  }

  buildGrillPrompt(wish: Wish): string {
    return [
      this.base.buildGrillPrompt(wish),
      '',
      'Software Delivery Additions:',
      '- Inspect git status, recent commits, architecture docs, AGENTS.md/README, and tests before raising any question.',
      '- In the Contract, include concrete target files/modules, invariants, and exact verification commands (typecheck/lint/test/build) inside acceptanceCriteria.',
    ].join('\n')
  }

  buildContractPrompt(wish: Wish): string {
    return [
      this.base.buildContractPrompt(wish),
      '',
      'Software Delivery Contract Requirements:',
      '- Every task must list concrete verification commands and measurable acceptanceCriteria so the coding Executor can self-verify before finishing.',
    ].join('\n')
  }

  buildTaskPrompt(wish: Wish, task: TaskNode): string {
    return [
      this.base.buildTaskPrompt(wish, task),
      '',
      'Engineering Execution Rules:',
      '- Make clean, minimal, well-tested changes adhering to repository conventions.',
      '- Run the task verification commands (typecheck, lint, tests) and report real observed exit codes/results in "summary".',
      '- Never fabricate test passes or silently weaken assertions.',
    ].join('\n')
  }

  buildReviewPrompt(wish: Wish, round: number): string {
    const contract = wish.contract
    const mode = round > 1 ? 're-review' : 'first-review'
    const prior = wish.reviewVerdicts[wish.reviewVerdicts.length - 1]
    const reportPath = path.join(this.reportDir, 'local', `${wish.id}-round-${round}.md`)
    const taskReports = (contract?.tasks ?? []).map(
      (t) => `- [${t.id}] ${t.title} (${t.status}): ${t.outputSummary ?? '(no summary)'}`,
    )

    return [
      `You are **身份：Review Agent** operating under the ClickVibe PR Analyze protocol (Round ${round} · Mode: ${mode}).`,
      '',
      `Workspace: ${wish.workspace}`,
      `Contract Fingerprint: ${contract?.fingerprint ?? 'unknown'}`,
      `Contract Goal: ${contract?.goal ?? wish.title}`,
      `Suggested Markdown Report Path: ${reportPath}`,
      '',
      'Contract Acceptance Criteria:',
      ...(contract?.acceptanceCriteria ?? []).map((c) => `- ${c}`),
      '',
      'Executor Task Reports:',
      ...taskReports,
      ...(prior
        ? [
            '',
            `Prior Round ${prior.round} Baseline: ${prior.baseline ?? 'unknown'} | Breaker: ${prior.breakerState ?? 'NORMAL'}`,
            `Prior Summary: ${prior.summary}`,
            'Prior Findings (MANDATORY: build closure ledger and rerun reproductions at exact current HEAD):',
            ...prior.findings.map((f, idx) => `${idx + 1}. ${f}`),
          ]
        : []),
      '',
      'ClickVibe PR Analyze Mandatory Workflow:',
      '1. Freeze exact baseline: inspect `git rev-parse HEAD` (and PR `baseRefOid`/`headRefOid` + CI checks via `gh pr view` if a PR exists). Never review against a floating branch name.',
      '2. Run all 5 passes: (1) Data-flow & roundtrip tracing, (2) Correctness/safety/state/concurrency invariants, (3) Contract completeness & architecture fit, (4) Compatibility/tests/scope drift, (5) Adversarial boundary & failure-path pass.',
      '3. Apply Occam gate to any requested new abstraction. Separate observed Fact vs Inference vs Recommendation.',
      '4. On re-review, perform mandatory Circuit Breaker Preflight: NORMAL | DESIGN_TRIPPED | EVIDENCE_TRIPPED | RELEASED, and state scopeAudit: NOT_REQUIRED | INCOMPLETE | COMPLETE.',
      '5. Save the two-layer Chinese Markdown report (Decision Brief + Technical Evidence Appendix) to the Suggested Markdown Report Path if writable.',
      '6. Strict LGTM gate: set `passed: true` ONLY when zero CRITICAL findings exist, required checks are green, baseline is stable, and no blocking breaker/INCOMPLETE audit remains.',
      '',
      'Respond ONLY with JSON:',
      '{"reviewMode":"' +
        mode +
        '","passed":true,"breakerState":"NORMAL","scopeAudit":"COMPLETE","baseline":"<exact-head-sha>","reportPath":"' +
        reportPath +
        '","summary":"...","decisionBrief":"(中文决策简报，一段话讲清结论、风险与下一步)","findings":[],"structuredFindings":[{"id":"f1","severity":"CRITICAL","confidence":9,"location":"src/file.ts:42","contractAnchor":"AC-1","summary":"...","evidence":"...","impact":"...","minimalClosure":"...","nonGoal":"..."}]}',
    ].join('\n')
  }

  buildReworkPrompt(wish: Wish, verdict: ReviewVerdict): string {
    return this.base.buildReworkPrompt(wish, verdict)
  }
}
