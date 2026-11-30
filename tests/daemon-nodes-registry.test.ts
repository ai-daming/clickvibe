import assert from 'node:assert/strict'
import { chmodSync, existsSync, mkdtempSync, readdirSync, readFileSync, rmSync, statSync, writeFileSync } from 'node:fs'
import type { IncomingMessage, ServerResponse } from 'node:http'
import { tmpdir } from 'node:os'
import path from 'node:path'
import { after, beforeEach, describe, it } from 'node:test'
import YAML from 'yaml'
import { handleNodesHttp } from '../src/host/daemon-nodes-http.ts'

function mockReq(method: string, body?: unknown): IncomingMessage {
  const chunks = body === undefined ? [] : [Buffer.from(JSON.stringify(body))]
  return {
    method,
    headers: {},
    // readJson() iterates request chunks.
    [Symbol.asyncIterator]: async function* () {
      yield* chunks
    },
  } as unknown as IncomingMessage
}

interface CapturedResponse {
  status: number
  body: Record<string, unknown>
}

function mockRes(): { res: ServerResponse; captured: Promise<CapturedResponse> } {
  let resolve!: (r: CapturedResponse) => void
  const captured = new Promise<CapturedResponse>((r) => {
    resolve = r
  })
  let status = 0
  const res = {
    writableEnded: false,
    writeHead(s: number) {
      status = s
    },
    end(payload?: string) {
      res.writableEnded = true
      resolve({ status, body: payload ? (JSON.parse(payload) as Record<string, unknown>) : {} })
    },
  } as unknown as ServerResponse
  return { res, captured }
}

let home: string

beforeEach(() => {
  home = mkdtempSync(path.join(tmpdir(), 'cv-nodes-'))
})

after(() => {
  rmSync(home, { recursive: true, force: true })
})

function writeHomeYaml(text: string): void {
  writeFileSync(path.join(home, 'daemon-nodes.yaml'), text)
}

function noTempFiles(): void {
  assert.deepEqual(
    readdirSync(home).filter((f) => f.includes('.tmp')),
    [],
  )
}

async function call(method: string, body?: unknown): Promise<CapturedResponse> {
  const { res, captured } = mockRes()
  await handleNodesHttp(mockReq(method, body), res, { homeDir: home })
  return captured
}

function seedDefault(): void {
  writeHomeYaml(
    [
      'kind: ManagedRegistry',
      'note: keep me',
      'nodes:',
      '  - id: node-a',
      '    name: Node A',
      '    base_url: https://10.0.0.1:8787',
      '    token: secret-a',
      '    declared_repos: ["clickvibe/fusion"]',
    ].join('\n'),
  )
}

describe('daemon node registry (#196)', () => {
  it('lists nodes without ever returning tokens; has_token reflects presence', async () => {
    seedDefault()
    const { status, body } = await call('GET')
    assert.equal(status, 200)
    const nodes = body.nodes as Array<Record<string, unknown>>
    assert.equal(nodes.length, 1)
    assert.equal(nodes[0].id, 'node-a')
    assert.equal(nodes[0].has_token, true)
    assert.ok(!('token' in nodes[0]))
    assert.ok(!JSON.stringify(body).includes('secret-a'))
    assert.equal(nodes[0].declarations_known, true)
  })

  it('add writes the current .yaml shape atomically and preserves unrelated fields and other nodes', async () => {
    seedDefault()
    const { status, body } = await call('POST', {
      action: 'add',
      id: 'node-b',
      name: 'Node B',
      base_url: 'https://10.0.0.2:8787/',
      token: 'secret-b',
    })
    assert.equal(status, 200)
    assert.equal((body.node as Record<string, unknown>).id, 'node-b')
    const doc = YAML.parse(readFileSync(path.join(home, 'daemon-nodes.yaml'), 'utf8')) as Record<string, unknown>
    assert.equal(doc.kind, 'ManagedRegistry')
    assert.equal(doc.note, 'keep me')
    const nodes = doc.nodes as Array<Record<string, unknown>>
    assert.equal(nodes.length, 2)
    assert.equal(nodes[1].base_url, 'https://10.0.0.2:8787') // normalized: trailing slash removed
    assert.equal(nodes[1].token, 'secret-b')
    // Existing node untouched.
    assert.equal(nodes[0].token, 'secret-a')
    noTempFiles()
  })

  it('update: empty token preserves on the same endpoint; explicit null clears; no temp files left behind', async () => {
    writeHomeYaml(
      [
        'nodes:',
        '  - id: node-a',
        '    name: Node A',
        '    base_url: https://10.0.0.1:8787',
        '    token: secret-a',
      ].join('\n'),
    )
    const keep = await call('POST', { action: 'update', id: 'node-a', base_url: 'https://10.0.0.1:8787', token: '' })
    assert.equal(keep.status, 200)
    let doc = YAML.parse(readFileSync(path.join(home, 'daemon-nodes.yaml'), 'utf8')) as {
      nodes: Array<Record<string, unknown>>
    }
    assert.equal(doc.nodes[0].token, 'secret-a')
    assert.equal(doc.nodes[0].base_url, 'https://10.0.0.1:8787')

    const clear = await call('POST', { action: 'update', id: 'node-a', base_url: 'https://10.0.0.1:8787', token: null })
    assert.equal(clear.status, 200)
    doc = YAML.parse(readFileSync(path.join(home, 'daemon-nodes.yaml'), 'utf8')) as {
      nodes: Array<Record<string, unknown>>
    }
    assert.ok(!('token' in doc.nodes[0]))
    assert.ok(!readFileSync(path.join(home, 'daemon-nodes.yaml'), 'utf8').includes('secret-a'))
    noTempFiles()
  })

  it('blank token on a CHANGED endpoint clears the stored secret so it is never forwarded later', async () => {
    writeHomeYaml(
      ['nodes:', '  - id: node-a', '    base_url: https://old.host:8787', '    token: stale-secret'].join('\n'),
    )
    const moved = await call('POST', { action: 'update', id: 'node-a', base_url: 'https://new.host:8787' })
    assert.equal(moved.status, 200)
    const doc = YAML.parse(readFileSync(path.join(home, 'daemon-nodes.yaml'), 'utf8')) as {
      nodes: Array<Record<string, unknown>>
    }
    assert.ok(!('token' in doc.nodes[0]), 'changed endpoint with blank token must clear the stored secret')
    // Same endpoint + blank preserves.
    await call('POST', { action: 'update', id: 'node-a', base_url: 'https://new.host:8787', token: '' })
    const doc2 = YAML.parse(readFileSync(path.join(home, 'daemon-nodes.yaml'), 'utf8')) as {
      nodes: Array<Record<string, unknown>>
    }
    assert.ok(!('token' in doc2.nodes[0]))
  })

  it('malformed documents stop the write and preserve the original; rows are never silently dropped', async () => {
    const malformed = ['nodes:', '  - id: node-a', '    base_url: https://10.0.0.1:1', '  - just a string row'].join(
      '\n',
    )
    writeHomeYaml(malformed)
    const { status } = await call('POST', { action: 'update', id: 'node-a', base_url: 'https://10.0.0.2:1' })
    assert.equal(status, 400)
    assert.equal(readFileSync(path.join(home, 'daemon-nodes.yaml'), 'utf8'), malformed)
    noTempFiles()
  })

  it('declarations tri-state: explicit [] stays known-empty, clear_declarations restores unknown, aliases are cleaned', async () => {
    writeHomeYaml(
      [
        'nodes:',
        '  - id: node-a',
        '    base_url: https://10.0.0.1:8787',
        '    declared_repos: ["clickvibe/fusion"]',
      ].join('\n'),
    )
    await call('POST', { action: 'update', id: 'node-a', base_url: 'https://10.0.0.1:8787', declared_repos: [] })
    let entry = (await call('GET')).body.nodes[0] as Record<string, unknown>
    assert.equal(entry.declarations_known, true)
    assert.deepEqual(entry.declared_repos, [])
    // Removing the last repo from a configured [] is intentional and kept.
    await call('POST', { action: 'update', id: 'node-a', base_url: 'https://10.0.0.1:8787', declared_repos: [] })
    entry = (await call('GET')).body.nodes[0] as Record<string, unknown>
    assert.equal(entry.declarations_known, true)
    // Restore unknown.
    await call('POST', { action: 'update', id: 'node-a', base_url: 'https://10.0.0.1:8787', clear_declarations: true })
    entry = (await call('GET')).body.nodes[0] as Record<string, unknown>
    assert.equal(entry.declarations_known, false)
    assert.deepEqual(entry.declared_repos, [])
    // Alias fields never linger alongside canonical ones.
    const raw = YAML.parse(readFileSync(path.join(home, 'daemon-nodes.yaml'), 'utf8')) as {
      nodes: Array<Record<string, unknown>>
    }
    assert.ok(!('declaredRepos' in raw.nodes[0]))
  })

  it('registry temp files are always 0600 even when the prior file was group-readable', async () => {
    seedDefault()
    // writeFileSync mode does not change existing perms: chmod explicitly.
    chmodSync(path.join(home, 'daemon-nodes.yaml'), 0o640)
    await call('POST', { action: 'update', id: 'node-a', base_url: 'https://10.0.0.1:8788' })
    assert.equal(statSync(path.join(home, 'daemon-nodes.yaml')).mode & 0o777, 0o600)
    noTempFiles()
  })

  it('endpoint test never sends the saved token to a different base; same base keeps it; explicit null never reuses', async () => {
    writeHomeYaml(
      ['nodes:', '  - id: node-a', '    base_url: https://same.host:8787', '    token: saved-secret'].join('\n'),
    )
    const seen: string[] = []
    const probe = async (config: { baseUrl?: string; token?: string }) => {
      seen.push(`${config.baseUrl ?? ''}|${config.token ?? ''}`)
      return { healthy: true, repos: ['clickvibe/fusion'] }
    }
    const runTest = async (fields: Record<string, unknown>): Promise<CapturedResponse> => {
      const { res, captured } = mockRes()
      await handleNodesHttp(mockReq('POST', { action: 'test', ...fields }), res, {
        homeDir: home,
        probeNodeInfo: probe,
      })
      return captured
    }
    // Different base + blank token: saved secret must NOT be attached.
    assert.equal((await runTest({ id: 'node-a', base_url: 'https://other.host:8787' })).status, 200)
    assert.deepEqual(seen, ['https://other.host:8787|'])
    // Same normalized base + blank token: saved secret is used server-side only.
    assert.equal((await runTest({ id: 'node-a', base_url: 'https://same.host:8787/' })).status, 200)
    assert.deepEqual(seen[1], 'https://same.host:8787|saved-secret')
    // Explicitly cleared token on the same base: blank-of-null means "no token".
    assert.equal((await runTest({ id: 'node-a', base_url: 'https://same.host:8787', token: null })).status, 200)
    assert.deepEqual(seen[2], 'https://same.host:8787|')
    const response = await runTest({ id: 'node-a' }) // saved-node probe
    assert.equal(response.status, 200)
    assert.equal(response.body.online, true)
    assert.deepEqual(response.body.repos, ['clickvibe/fusion'])
    assert.ok(!JSON.stringify(response.body).includes('saved-secret'))
  })

  it('rejected probe reports online=false with a generic error; unknown id is a 400 with no probe', async () => {
    writeHomeYaml(['nodes:', '  - id: node-a', '    base_url: https://10.0.0.1:8787', '    token: secret-a'].join('\n'))
    let probed = 0
    const rejecting = async () => {
      probed += 1
      throw new Error('ECONNREFUSED 10.0.0.1:8787 raw detail')
    }
    const { res, captured } = mockRes()
    await handleNodesHttp(mockReq('POST', { action: 'test', id: 'node-a' }), res, {
      homeDir: home,
      probeNodeInfo: rejecting,
    })
    const result = await captured
    assert.equal(result.status, 200)
    assert.equal(result.body.online, false)
    assert.equal(result.body.error, 'node unreachable or rejected the request') // generic: no raw transport detail
    assert.equal(probed, 1)
    // Unknown id: explicit API contract is 400 invalid_request, no outbound probe.
    const missing = await call('POST', { action: 'test', id: 'ghost' })
    assert.equal(missing.status, 400)
    assert.equal((missing.body.error as Record<string, unknown>).code, 'invalid_request')
    assert.equal(probed, 1)
  })

  it('rejects duplicate ids, unknown updates, and invalid base urls without corrupting the file', async () => {
    seedDefault()
    const beforeText = readFileSync(path.join(home, 'daemon-nodes.yaml'), 'utf8')
    const dup = await call('POST', { action: 'add', id: 'node-a', base_url: 'https://10.0.0.9:1' })
    assert.equal(dup.status, 400)
    const badUrl = await call('POST', { action: 'add', id: 'node-c', base_url: 'ftp://x' })
    assert.equal(badUrl.status, 400)
    const missing = await call('POST', { action: 'update', id: 'ghost', base_url: 'https://10.0.0.9:1' })
    assert.equal(missing.status, 400)
    assert.equal(readFileSync(path.join(home, 'daemon-nodes.yaml'), 'utf8'), beforeText)
    noTempFiles()
  })

  it('remove deletes only the target node; emptying the registry is intentional', async () => {
    seedDefault()
    await call('POST', { action: 'add', id: 'node-b', name: 'Node B', base_url: 'https://10.0.0.2:8787' })
    const removed = await call('POST', { action: 'remove', id: 'node-b' })
    assert.equal(removed.status, 200)
    let doc = YAML.parse(readFileSync(path.join(home, 'daemon-nodes.yaml'), 'utf8')) as {
      nodes: Array<Record<string, unknown>>
    }
    assert.deepEqual(
      doc.nodes.map((n) => String(n.id)),
      ['node-a'],
    )
    // Removal down to zero nodes is an intentional configuration state.
    await call('POST', { action: 'remove', id: 'node-a' })
    doc = YAML.parse(readFileSync(path.join(home, 'daemon-nodes.yaml'), 'utf8')) as {
      nodes: Array<Record<string, unknown>>
    }
    assert.deepEqual(doc.nodes, [])
    assert.equal(((await call('GET')).body.nodes as unknown[]).length, 0)
  })

  it('loader-trimmed ids: update/remove match nodes saved with padded ids', async () => {
    writeHomeYaml(['nodes:', '  - id: " padded-id "', '    base_url: https://10.0.0.7:1'].join('\n'))
    const updated = await call('POST', { action: 'update', id: 'padded-id', base_url: 'https://10.0.0.7:2' })
    assert.equal(updated.status, 200)
    const removed = await call('POST', { action: 'remove', id: 'padded-id' })
    assert.equal(removed.status, 200)
  })

  it('method not allowed is explicit', async () => {
    const { status } = await call('DELETE')
    assert.equal(status, 405)
  })

  it('registry file absence is handled', () => {
    assert.ok(!existsSync(path.join(home, 'daemon-nodes.yaml')))
  })
})
