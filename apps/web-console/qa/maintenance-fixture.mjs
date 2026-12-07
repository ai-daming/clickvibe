export const REPO = 'fixture-owner/maintenance-demo'
export const PLAYBOOKS = [
  ['prune-code', 'Prune redundant code', 'Target a 30%–50% reduction in scoped code while preserving behavior.'],
  [
    'bugs-to-proptests',
    'Turn bug fixes into property tests',
    'Trace recent fixes to executable regression properties.',
  ],
  [
    'invariants-audit',
    'Audit invariants',
    'State assumptions and substantiate invariants with proofs or reproducible counterexamples.',
  ],
  ['rules-audit', 'Audit engineering rules', 'Trace written engineering rules to enforceable checks and evidence.'],
].map(([id, title, description]) => ({ id, title, description }))

export const DRAFT = {
  title: 'Prune redundant code: src/fixture',
  body: '## Problem & Evidence\n- Fixture scope\n\n## Goal\n- Remove redundant code\n\n## Dependencies\n- None\n',
}
export const ISSUE_URL = `https://github.com/${REPO}/issues/3170`
export const SCAN_WARNING = 'The discovery scan trigger is unavailable.'
export const PENDING_SCOPE = 'src/persistent-pending'

// Present the managed failure at the app fetch boundary so the QA runner
// treats browser console and wire errors outside this assertion as failures.
export function installMaintenanceFailure() {
  const fetchFixture = window.fetch.bind(window)
  window.fetch = async (input, init) => {
    const response = await fetchFixture(input, init)
    if (input !== '/api/v1/maintenance/issues') return response
    // Finish the wire request before the harness can reload the document.
    const bytes = await response.arrayBuffer()
    const status = Number(response.headers.get('X-QA-Managed-Status')) || response.status
    return new Response(bytes, { status, headers: response.headers })
  }
}

export function createMaintenanceFixture(metadata, sendJSON) {
  const requests = []
  let reservation
  let pendingReservation
  let publications = 0
  return async (req, res, url) => {
    const path = url.pathname
    if (path === '/qa/maintenance-requests') {
      sendJSON(res, 200, { requests, publications })
      return true
    }
    if (!path.startsWith('/api/v1/maintenance/')) return false
    let body = ''
    for await (const chunk of req) body += chunk
    const key = req.headers['idempotency-key'] ?? null
    requests.push({ path, method: req.method, body, key, contentType: req.headers['content-type'], ...metadata(req) })
    if (path === '/api/v1/maintenance/playbooks' && req.method === 'GET') {
      sendJSON(res, 200, { playbooks: PLAYBOOKS })
    } else if (path === '/api/v1/maintenance/playbooks/preview' && req.method === 'POST') {
      sendJSON(res, 200, DRAFT)
    } else if (path === '/api/v1/maintenance/issues' && req.method === 'POST' && key) {
      const pending = JSON.parse(body).target_scope === PENDING_SCOPE
      if (pending && (!pendingReservation || (pendingReservation.key === key && pendingReservation.body === body))) {
        pendingReservation ??= { key, body }
        // Leave the reservation pending across requests and browser reloads.
        res.setHeader('X-QA-Managed-Status', '409')
        sendJSON(res, 200, {
          error: {
            code: 'idempotency_key_pending',
            message: 'GitHub issue creation is in progress or its outcome is unconfirmed.\n token=fixture-secret',
          },
        })
      } else if (!pending && !reservation) {
        reservation = { key, body }
        publications += 1
        // Simulate an ambiguous proxy response after the journal has confirmed creation.
        res.setHeader('X-QA-Managed-Status', '502')
        sendJSON(res, 200, {
          error: { code: 'proxy_failure', message: 'Upstream response lost\n token=fixture-secret' },
        })
      } else if (!pending && reservation?.key === key && reservation.body === body) {
        res.setHeader('Idempotent-Replay', 'true')
        sendJSON(res, 201, { issue_number: 3170, issue_url: ISSUE_URL, title: DRAFT.title, scan_warning: SCAN_WARNING })
      } else {
        sendJSON(res, 409, {
          error: { code: 'idempotency_key_conflict', message: 'Original key and body required by fixture.' },
        })
      }
    } else {
      sendJSON(res, 400, { error: { code: 'invalid_request', message: 'Unexpected maintenance request.' } })
    }
    return true
  }
}
