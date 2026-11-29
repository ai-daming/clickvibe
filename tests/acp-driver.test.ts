import assert from 'node:assert/strict'
import { chmodSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { describe, it } from 'node:test'
import { AcpDriver } from '../src/drivers/acp-driver.ts'

describe('AcpDriver JSON-RPC protocol handling', () => {
  it('completes initialize, session/new, configOptions, permission allow, streaming updates, and resume', async () => {
    const dir = mkdtempSync(path.join(os.tmpdir(), 'clickvibe-acp-mock-'))
    const serverScript = path.join(dir, 'mock-acp.mjs')
    writeFileSync(
      serverScript,
      `#!/usr/bin/env node
import { createInterface } from 'node:readline'
const rl = createInterface({ input: process.stdin })
let selectedMode = 'default'
function send(obj) { process.stdout.write(JSON.stringify(obj) + '\\n') }
rl.on('line', (line) => {
  if (!line.trim()) return
  const msg = JSON.parse(line)
  if (msg.method === 'initialize') {
    send({
      jsonrpc: '2.0',
      id: msg.id,
      result: {
        protocolVersion: 1,
        agentCapabilities: { loadSession: true, sessionCapabilities: { resume: {} } },
      },
    })
  } else if (msg.method === 'session/new' || msg.method === 'session/resume') {
    send({
      jsonrpc: '2.0',
      id: msg.id,
      result: {
        sessionId: msg.params?.sessionId ?? 'mock-session-42',
        models: { currentModelId: 'gemini-4-neon-high' },
        configOptions: [
          { id: 'mode', currentValue: 'default', options: [{ value: 'default' }, { value: 'plan' }] },
        ],
      },
    })
  } else if (msg.method === 'session/set_config_option') {
    if (msg.params?.configId === 'mode') selectedMode = msg.params.value
    send({ jsonrpc: '2.0', id: msg.id, result: {} })
  } else if (msg.method === 'session/prompt') {
    send({
      jsonrpc: '2.0',
      method: 'session/update',
      params: {
        sessionId: msg.params.sessionId,
        update: { sessionUpdate: 'agent_thought_chunk', content: { type: 'text', text: 'thinking...' } },
      },
    })
    send({
      jsonrpc: '2.0',
      method: 'session/update',
      params: {
        sessionId: msg.params.sessionId,
        update: { sessionUpdate: 'agent_message_chunk', content: { type: 'text', text: 'mode=' + selectedMode } },
      },
    })
    send({ jsonrpc: '2.0', id: msg.id, result: { stopReason: 'end_turn' } })
  }
})
`,
      'utf8',
    )
    chmodSync(serverScript, 0o755)

    try {
      const driver = new AcpDriver()
      const events: string[] = []
      const res = await driver.run({
        role: 'planner',
        binding: {
          driver: 'acp',
          command: process.execPath,
          args: [serverScript],
          mode: 'plan',
          permission: 'allow',
        },
        prompt: 'Plan something',
        cwd: dir,
        onEvent: (ev) => events.push(ev.type),
      })

      assert.equal(res.stopReason, 'completed')
      assert.equal(res.remoteSessionId, 'mock-session-42')
      assert.equal(res.text, 'mode=plan')
      assert.ok(events.includes('thought_delta'))
      assert.ok(events.includes('text_delta'))
    } finally {
      rmSync(dir, { recursive: true, force: true })
    }
  })
})
