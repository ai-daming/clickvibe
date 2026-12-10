type RecordValue = Record<string, unknown>
export type LogKind =
  | 'message'
  | 'thinking'
  | 'file_read'
  | 'file_edit'
  | 'bash'
  | 'tool'
  | 'result'
  | 'error'
  | 'turn'
  | 'unknown'

export interface TraceEntry {
  kind: LogKind
  label: string
  text?: string
  markdown?: boolean
  timestamp?: string
  tokensIn?: number
  tokensOut?: number
  raw: string
}

type Activity = Pick<TraceEntry, 'kind' | 'label' | 'text' | 'markdown'>

const labels: Record<LogKind, string> = {
  message: 'Message',
  thinking: 'Thinking',
  file_read: 'Read file',
  file_edit: 'Edit file',
  bash: 'Shell command',
  tool: 'Tool call',
  result: 'Result',
  error: 'Error',
  turn: 'Run event',
  unknown: 'Unknown event',
}

function record(value: unknown): RecordValue {
  return value !== null && typeof value === 'object' && !Array.isArray(value) ? (value as RecordValue) : {}
}

function text(value: unknown): string | undefined {
  return typeof value === 'string' && value !== '' ? value : undefined
}

function number(value: unknown): number | undefined {
  return typeof value === 'number' && Number.isFinite(value) && value >= 0 ? value : undefined
}

function decodeDetail(detail: unknown): unknown {
  // Older adapters stored native frames as strings. A JSON string containing
  // a frame appears in both the original adapter and wrapped historical logs.
  let value = detail
  for (let pass = 0; pass < 2 && typeof value === 'string'; pass++) {
    if (!/^\s*["{[]/.test(value)) break
    try {
      const parsed: unknown = JSON.parse(value)
      if (typeof parsed !== 'object' && typeof parsed !== 'string') break
      // Keep ordinary quoted prose intact.
      if (typeof parsed === 'string' && !/^\s*["{[]/.test(parsed)) break
      value = parsed
    } catch {
      break
    }
  }
  return value
}

function activity(
  kind: LogKind,
  label = labels[kind],
  content?: string,
  markdown = kind === 'message' || kind === 'thinking',
) {
  return { kind, label, ...(content !== undefined && { text: content, markdown }) } satisfies Activity
}

function joined(values: unknown[], separator = '\n'): string | undefined {
  return values.flatMap((value) => text(value) ?? []).join(separator) || undefined
}

function blocks(value: unknown): RecordValue[] {
  return Array.isArray(value) ? value.map(record) : []
}

function tool(name: string, input: unknown, output?: string): Activity {
  const args = record(input)
  const kind = /^(read|grep|find|ls|glob)$/i.test(name)
    ? 'file_read'
    : /^(edit|write|notebookedit)$/i.test(name)
      ? 'file_edit'
      : /^(bash|execute)$/i.test(name)
        ? 'bash'
        : 'tool'
  return activity(kind, name, joined([args.command, args.path ?? args.file_path ?? args.pattern, output]))
}

function codex(frame: RecordValue, event: string): Activity | undefined {
  const params = record(frame.params)
  const item = record(params.item ?? frame.item)
  const turn = record(params.turn)
  switch (item.type) {
    case 'agentMessage':
    case 'agent_message':
      return activity(item.phase === 'commentary' ? 'thinking' : 'message', undefined, text(item.text))
    case 'reasoning':
      return activity(
        'thinking',
        undefined,
        joined(Array.isArray(item.summary) ? item.summary : [item.summary]) ?? text(item.text),
      )
    case 'commandExecution':
    case 'command_execution':
      return activity('bash', undefined, joined([item.command, item.aggregatedOutput ?? item.aggregated_output]))
    case 'fileChange':
    case 'file_change':
      return activity('file_edit', undefined, joined(blocks(item.changes).map((change) => change.path)))
    case 'mcpToolCall':
    case 'mcp_tool_call':
    case 'dynamicToolCall':
    case 'web_search':
      return activity('tool', text(item.tool) ?? text(item.query), text(item.status))
  }
  if (event === 'item/agentMessage/delta') return activity('message', undefined, text(params.delta))
  if (event.includes('reasoning') && typeof params.delta === 'string')
    return activity('thinking', undefined, params.delta)
  if (event === 'item/commandExecution/outputDelta') return activity('bash', undefined, text(params.delta))
  if (event === 'turn/completed' || event === 'turn.completed') return activity('result', undefined, text(turn.status))
  if (event === 'error' || event === 'turn.failed')
    return activity('error', undefined, text(record(params.error ?? frame.error).message) ?? text(frame.message))
  return undefined
}

function acp(frame: RecordValue): Activity | undefined {
  const update = record(record(frame.params).update)
  const content = record(update.content)
  const call = record(update.toolCall)
  switch (update.sessionUpdate) {
    case 'agent_message_chunk':
    case 'user_message_chunk':
      return activity('message', undefined, text(content.text))
    case 'agent_thought_chunk':
      return activity('thinking', undefined, text(content.text))
    case 'tool_call':
    case 'tool_call_update': {
      const kind = update.kind ?? call.kind
      const category =
        kind === 'read' ? 'file_read' : kind === 'edit' ? 'file_edit' : kind === 'execute' ? 'bash' : 'tool'
      return activity(category, text(update.title ?? call.title), joined([update.status, content.text]))
    }
  }
  return undefined
}

function pi(frame: RecordValue, event: string): Activity | undefined {
  const message = record(frame.message)
  const delta = record(frame.assistantMessageEvent)
  const parts = blocks(message.content)
  if (event.startsWith('tool_execution')) {
    const result = record(frame.result ?? frame.partialResult)
    return tool(
      text(frame.toolName) ?? labels.tool,
      frame.args,
      joined(blocks(result.content).map((part) => part.text)),
    )
  }
  if (event === 'message_update') {
    if (text(delta.type)?.startsWith('thinking_'))
      return activity('thinking', undefined, text(delta.delta ?? delta.content))
    if (text(delta.type)?.startsWith('text_')) return activity('message', undefined, text(delta.delta ?? delta.content))
  }
  if (event === 'message_end' || event === 'message_start' || event === 'message_update') {
    const publicText = joined(parts.filter((part) => part.type === 'text').map((part) => part.text))
    if (publicText) return activity(message.stopReason === 'toolUse' ? 'thinking' : 'message', undefined, publicText)
    const call = parts.find((part) => part.type === 'toolCall')
    if (call) return tool(text(call.name) ?? labels.tool, call.arguments)
    const thinking = joined(parts.filter((part) => part.type === 'thinking').map((part) => part.thinking))
    if (thinking) return activity('thinking', undefined, thinking)
  }
  return undefined
}

function claude(frame: RecordValue, event: string): Activity | undefined {
  if (event === 'stream_event') {
    const inner = record(frame.event)
    return claude(inner, text(inner.type) ?? '')
  }
  if (event === 'content_block_start' || event === 'content_block_delta') {
    const part = record(frame.content_block ?? frame.delta)
    switch (part.type) {
      case 'tool_use':
        return tool(text(part.name) ?? labels.tool, part.input)
      case 'input_json_delta':
        return activity('tool', undefined, text(part.partial_json))
      case 'thinking':
      case 'thinking_delta':
      case 'redacted_thinking':
        return activity('thinking', undefined, text(part.thinking))
      case 'text':
      case 'text_delta':
        return activity('message', undefined, text(part.text))
    }
  }
  if (event === 'assistant' || event === 'user') {
    const parts = blocks(record(frame.message).content)
    const call = parts.find((part) => part.type === 'tool_use')
    if (call) return tool(text(call.name) ?? labels.tool, call.input)
    const result = parts.find((part) => part.type === 'tool_result')
    if (result)
      return activity(
        result.is_error ? 'error' : 'tool',
        'Tool result',
        text(result.content) ?? joined(blocks(result.content).map((part) => part.text)),
      )
    const prose = joined(parts.filter((part) => part.type === 'text').map((part) => part.text))
    if (prose) return activity('message', undefined, prose)
    const thought = joined(parts.filter((part) => part.type === 'thinking').map((part) => part.thinking))
    if (thought) return activity('thinking', undefined, thought)
  }
  if (event === 'result')
    return activity(
      frame.is_error ? 'error' : 'result',
      undefined,
      text(frame.result) ?? joined(Array.isArray(frame.errors) ? frame.errors : []),
    )
  return undefined
}

function daemonKind(value: string | undefined): LogKind {
  if (value === 'stderr' || value === 'tool_error') return 'error'
  return value !== undefined && Object.hasOwn(labels, value) ? (value as LogKind) : 'unknown'
}

function describe(outer: string | undefined, detail: unknown, backend?: string): Activity {
  const frame = record(detail)
  if (outer === 'agent_selection' || outer === 'model_observation') {
    const selection = [
      ['Tool', text(frame.backend)],
      ['Connection', text(frame.provider)],
      ['Configured model', text(frame.configured_model)],
      ['Reported model', text(frame.reported_model)],
    ].flatMap(([name, value]) => (value ? [`${name} ${value}`] : []))
    const label = outer === 'model_observation' ? 'Agent model' : 'Agent selection'
    return activity('turn', label, selection.join(' · ') || undefined)
  }
  const event = text(frame.method) ?? text(frame.type) ?? ''
  const kind = daemonKind(outer)
  const native =
    event === 'session/update'
      ? acp(frame)
      : event.startsWith('item/') ||
          event.startsWith('item.') ||
          event.startsWith('turn/') ||
          event.startsWith('turn.') ||
          backend === 'codex'
        ? codex(frame, event)
        : event.startsWith('message_') || event.startsWith('tool_execution') || backend === 'pi'
          ? (pi(frame, event) ?? claude(frame, event))
          : claude(frame, event)
  if (native) {
    // A daemon category can carry information absent from a partial native frame.
    if (
      kind !== 'unknown' &&
      kind !== 'turn' &&
      native.kind !== kind &&
      native.kind !== 'error' &&
      (native.kind === 'tool' || (kind === 'thinking' && native.kind === 'message'))
    ) {
      return activity(kind, native.label === labels[native.kind] ? undefined : native.label, native.text)
    }
    return native
  }

  const content =
    text(detail) ??
    joined([frame.summary, frame.text, frame.message, frame.path ?? frame.file_path, frame.command, frame.status])
  const label = event || (kind === 'unknown' || outer === 'stderr' ? outer : undefined)
  if (kind === 'result' && typeof frame.text === 'string') return activity(kind, label, content, true)
  return activity(kind, label, content)
}

export function normalizeLogLine(raw: string, backend?: string): TraceEntry {
  let parsed: unknown
  try {
    parsed = JSON.parse(raw)
  } catch {
    return { ...activity('unknown', 'Invalid NDJSON'), raw }
  }
  const entry = record(parsed)
  const type = text(entry.type)
  const timestamp = text(entry.ts)
  const tokensIn = number(entry.tokens_in)
  const tokensOut = number(entry.tokens_out)
  const detail = Object.hasOwn(entry, 'detail') ? decodeDetail(entry.detail) : entry
  return {
    ...describe(type, detail, backend),
    ...(timestamp !== undefined && { timestamp }),
    ...(tokensIn !== undefined && { tokensIn }),
    ...(tokensOut !== undefined && { tokensOut }),
    raw,
  }
}
