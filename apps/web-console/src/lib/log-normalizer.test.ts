import { describe, expect, it } from 'vitest'
import { normalizeLogLine } from './log-normalizer'

describe('run log normalization', () => {
  it('distinguishes the selected model from the model the backend reported', () => {
    const raw = JSON.stringify({
      type: 'agent_selection',
      detail: {
        backend: 'claude',
        provider: 'deepseek',
        configured_model: 'deepseek-pro',
        reported_model: 'deepseek-v4-pro',
      },
    })
    expect(normalizeLogLine(raw, 'claude')).toMatchObject({
      kind: 'turn',
      label: 'Agent selection',
      text: 'Tool claude · Connection deepseek · Configured model deepseek-pro · Reported model deepseek-v4-pro',
    })
  })

  it('renders reported model observations from the run trace', () => {
    const log = normalizeLogLine(
      JSON.stringify({
        type: 'model_observation',
        detail: { configured_model: 'haiku', reported_model: 'claude-haiku-fixture' },
      }),
      'claude',
    )
    expect(log).toMatchObject({
      kind: 'turn',
      label: 'Agent model',
      text: 'Configured model haiku · Reported model claude-haiku-fixture',
    })
  })

  it.each([
    [
      'pi',
      'thinking',
      {
        type: 'message_end',
        message: {
          role: 'assistant',
          stopReason: 'toolUse',
          content: [
            { type: 'thinking', thinking: 'private trace' },
            { type: 'text', text: 'Review package versions.' },
          ],
        },
      },
      'thinking',
      'Review package versions.',
    ],
    [
      'pi',
      'turn',
      { type: 'tool_execution_start', toolName: 'read', args: { path: 'README.md' } },
      'file_read',
      'README.md',
    ],
    [
      'pi',
      'message',
      { type: 'message_update', assistantMessageEvent: { type: 'text_delta', delta: 'New text' } },
      'message',
      'New text',
    ],
    [
      'codex',
      'thinking',
      {
        method: 'item/completed',
        params: { item: { type: 'reasoning', summary: ['Inspect the contract.'], content: ['private trace'] } },
      },
      'thinking',
      'Inspect the contract.',
    ],
    [
      'codex',
      'turn',
      { type: 'item.completed', item: { type: 'command_execution', command: 'pwd', aggregated_output: '/work' } },
      'bash',
      'pwd\n/work',
    ],
    ['codex', 'message', { method: 'item/agentMessage/delta', params: { delta: 'Working' } }, 'message', 'Working'],
    [
      'claude',
      'turn',
      { type: 'stream_event', event: { type: 'content_block_delta', delta: { type: 'text_delta', text: 'Changed' } } },
      'message',
      'Changed',
    ],
    [
      'claude',
      'file_edit',
      {
        type: 'assistant',
        message: { content: [{ type: 'tool_use', name: 'Edit', input: { file_path: 'src/index.ts' } }] },
      },
      'file_edit',
      'src/index.ts',
    ],
    ['claude', 'result', { type: 'result', is_error: true, errors: ['Failed'] }, 'error', 'Failed'],
    [
      'acp',
      'thinking',
      {
        method: 'session/update',
        params: { update: { sessionUpdate: 'agent_thought_chunk', content: { type: 'text', text: 'Plan' } } },
      },
      'thinking',
      'Plan',
    ],
    [
      'acp',
      'turn',
      {
        method: 'session/update',
        params: { update: { sessionUpdate: 'tool_call', kind: 'execute', title: 'Tests', status: 'in_progress' } },
      },
      'bash',
      'in_progress',
    ],
    [
      'acp',
      'message',
      {
        method: 'session/update',
        params: { update: { sessionUpdate: 'agent_message_chunk', content: { type: 'text', text: 'Response' } } },
      },
      'message',
      'Response',
    ],
  ] as const)('normalizes %s native detail in object and encoded forms', (backend, type, frame, kind, text) => {
    for (const detail of [frame, JSON.stringify(frame), JSON.stringify(JSON.stringify(frame))]) {
      const raw = JSON.stringify({ type, detail })
      expect(normalizeLogLine(raw, backend)).toMatchObject({ kind, text, raw })
      expect(normalizeLogLine(raw)).toMatchObject({ kind, text })
    }
  })

  it('keeps plain strings, daemon results, and tokens', () => {
    const raw =
      ' {"type":"result","ts":"2026-08-02T10:20:30Z","tokens_in":0,"tokens_out":5,"detail":{"status":"completed","summary":"Done"}} '
    expect(normalizeLogLine(raw, 'codex')).toMatchObject({
      kind: 'result',
      text: 'Done\ncompleted',
      timestamp: '2026-08-02T10:20:30Z',
      tokensIn: 0,
      tokensOut: 5,
      raw,
    })
    expect(normalizeLogLine('{"type":"message","detail":"\\"Quoted prose\\""}').text).toBe('"Quoted prose"')
  })

  it('keeps malformed and unknown data exactly', () => {
    const unknown = '  {"detail":{"arbitrary":[1,{"x":null}]},"type":"custom"}  '
    expect(normalizeLogLine(unknown)).toEqual({ kind: 'unknown', label: 'custom', raw: unknown })
    expect(normalizeLogLine('broken\r')).toEqual({ kind: 'unknown', label: 'Invalid NDJSON', raw: 'broken\r' })
    expect(normalizeLogLine('null').raw).toBe('null')
  })

  it('keeps daemon types when provider detail has no recognizable classification', () => {
    expect(normalizeLogLine('{"type":"file_read","detail":{"type":"other","path":"notes.md"}}')).toMatchObject({
      kind: 'file_read',
      text: 'notes.md',
    })
    expect(
      normalizeLogLine(
        '{"type":"thinking","detail":{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"update"}}}',
      ),
    ).toMatchObject({
      kind: 'thinking',
      text: 'update',
    })
  })
})
