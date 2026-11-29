import type { ReviewVerdict, TaskNode, Wish } from '../core/types.ts'

export interface WorkflowPack {
  readonly id: string
  readonly name: string
  readonly description: string
  buildGrillPrompt(wish: Wish): string
  buildContractPrompt(wish: Wish): string
  buildTaskPrompt(wish: Wish, task: TaskNode): string
  buildReviewPrompt(wish: Wish, round: number): string
  buildReworkPrompt(wish: Wish, verdict: ReviewVerdict): string
}
