import type { Input, InputAttachment, InputDecision, Session } from './intake-api'

export interface MessageRef {
  messageId: string
  version: number
}

export interface MessageInputOptions {
  id: string
  text: string
  attachments: InputAttachment[]
  quote?: MessageRef | undefined
  correction?: MessageRef | undefined
  decisions?: InputDecision[] | undefined
}

export interface ActionInputOptions {
  createOnly?: boolean
  publishMaterialIds?: string[]
}

const TERMINAL = new Set(['completed', 'cancelled'])

export function effectiveDecisions(decisions: InputDecision[] | undefined): InputDecision[] | undefined {
  const valid = (decisions ?? []).filter((decision) => decision.source_id !== '' && decision.subject.trim() !== '')
  return valid.length > 0 ? valid : undefined
}

export function buildMessageInput(options: MessageInputOptions): Input {
  const input: Input = {
    id: options.id,
    kind: 'message',
    text: options.text,
    attachments: options.attachments,
  }
  if (options.quote) input.parent_message_id = options.quote.messageId
  if (options.correction) input.replaces_message_id = options.correction.messageId
  const decisions = effectiveDecisions(options.decisions)
  if (decisions) input.decisions = decisions
  return input
}

export function buildActionInput(session: Session, kind: string, id: string, options?: ActionInputOptions): Input {
  const input: Input = { id, kind, revision: session.revision }
  if (kind === 'confirm' && options?.createOnly) input.create_only = true
  if (kind === 'confirm' && options?.publishMaterialIds?.length) input.publish_material_ids = options.publishMaterialIds
  return input
}

export function composerBlocked(status: string | undefined, unresolved: boolean): boolean {
  if (unresolved) return true
  if (!status) return true
  return status === 'cancelled' || status === 'write_unknown'
}

export function actionsBlocked(status: string | undefined, unresolved: boolean): boolean {
  if (unresolved) return true
  if (!status) return true
  if (TERMINAL.has(status)) return true
  return status === 'write_unknown'
}
