import type { Item, Message } from '../api/types'
import { interventionAutoWait, liveQuestionId, replyWaitId } from './intervention'
import { recommendedOf } from './recommended'

// #1065: the ONE shared frontend confirmation of which pending question may
// offer one-click choices, consumed by both real entries (待我处理 detail
// and 关联工单待办). Running live: the desk's live question identity is the
// replyable question. Truly persisted: a needs_input handback whose
// structured result carries the verified wait identity — on the Server that
// identity IS the original Lead comment's request id, so the option click
// sends the same value as question_id AND expected_wait_id. Everything else
// is excluded exactly as the shared classification excludes it: automatic
// waits, open body proposals, approval holds, queue verification and
// closed/cancelled work never yield a choice target; legacy holds without a
// verified original question keep free input only.
export interface ReplyChoiceTarget {
  // The question identity an option click binds to: the live question id,
  // or the persisted hold's verified wait identity (the Lead comment's
  // request id).
  questionId: string
  // expected_wait_id the click must carry — always the same verified
  // identity the reply is bound to (Server: question_id == expected_wait_id).
  waitId: string
  persisted: boolean
}

export function replyChoiceTarget(item?: Item): ReplyChoiceTarget | undefined {
  if (!item || item.proposal || item.approval || interventionAutoWait(item)) return undefined
  const waitId = replyWaitId(item)
  if (!waitId) return undefined
  if (item.status === 'needs_input') {
    // The Server's persisted option branch accepts question_id only when it
    // equals the hold's verified wait identity (the original Lead comment's
    // request id). Anything else stays free-input.
    return { questionId: waitId, waitId, persisted: true }
  }
  const liveId = liveQuestionId(item)
  return liveId && liveId === waitId ? { questionId: liveId, waitId: liveId, persisted: false } : undefined
}

// The options shown for a choice target: the original Lead comment's own
// options, read from the existing discussion read — never copied onto the
// Item and never inferred from the question text. No bound comment (or a
// comment without real options) means no clickable choices: the legacy hold
// keeps its free-input composer.
export function boundChoices(
  messages: Message[],
  target: ReplyChoiceTarget,
): { options: string[]; recommended: string } | undefined {
  const lead = messages.find((message) => message.role === 'lead' && message.request_id === target.questionId)
  if (!lead) return undefined
  const options = (lead.options ?? []).filter((option) => typeof option === 'string' && option.trim() !== '')
  if (options.length === 0) return undefined
  return { options, recommended: recommendedOf(lead, options) }
}
