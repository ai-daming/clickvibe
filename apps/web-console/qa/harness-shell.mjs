import { authStatus, FIXTURE_PASSWORD, FIXTURE_USERNAME, hasSession } from './auth-helpers.mjs'

const $ = (id) => document.getElementById(id)
const FRAME_390 = $('frame-390')

function mark(id, ok, text) {
  const el = $(id)
  el.textContent = text
  el.className = ok ? 'ok' : 'fail'
}

/** Wait until predicate(observed) holds, polling the live DOM. */
function waitFor(poll, predicate, timeoutMs = 8000) {
  return new Promise((resolvePromise, rejectPromise) => {
    const deadline = performance.now() + timeoutMs
    const tick = () => {
      let observed
      try {
        observed = poll()
      } catch {
        observed = null
      }
      if (predicate(observed)) {
        resolvePromise(observed)
        return
      }
      if (performance.now() > deadline) {
        rejectPromise(new Error('timeout waiting for ' + (poll.name || 'condition')))
        return
      }
      setTimeout(tick, 100)
    }
    tick()
  })
}

const doc = (frame) => frame.contentDocument
const win = (frame) => frame.contentWindow
const q = (frame, selector) => doc(frame)?.querySelector(selector)

/** Drive a React controlled input with native setter + input event. */
function typeInto(frame, selector, value) {
  const input = q(frame, selector)
  if (!input) throw new Error('missing input ' + selector)
  const W = win(frame)
  const setter = Object.getOwnPropertyDescriptor(W.HTMLInputElement.prototype, 'value').set
  setter.call(input, value)
  input.dispatchEvent(new W.Event('input', { bubbles: true }))
}

function clickIn(frame, selector) {
  const el = q(frame, selector)
  if (!el) throw new Error('missing element ' + selector)
  el.click()
}

// --- Layout assertions over real iframe viewports -------------------------
// The console has two layout phases: the login gate (no shell chrome) and the
// signed-in shell (header + tabs/sidebar). Assertions run per phase.
function gateLayoutReport(frame) {
  const d = doc(frame)
  const de = d.documentElement
  const lines = []
  const okAll = []
  const push = (ok, line) => {
    okAll.push(ok)
    lines.push((ok ? 'PASS ' : 'FAIL ') + line)
  }

  push(de.scrollWidth === de.clientWidth, `no horizontal overflow (${de.scrollWidth} <= ${de.clientWidth})`)
  for (const control of d.querySelectorAll('form input, form button')) {
    const rect = control.getBoundingClientRect()
    push(rect.width >= 40 && rect.height >= 40, `${control.tagName.toLowerCase()} at least 40px`)
  }
  push(d.querySelector('form input') && d.querySelector('form button'), 'sign-in form rendered')
  return { ok: okAll.every(Boolean), lines }
}

function shellLayoutReport(frame, mobile) {
  const d = doc(frame)
  const de = d.documentElement
  const W = win(frame)
  const lines = []
  const okAll = []
  const push = (ok, line) => {
    okAll.push(ok)
    lines.push((ok ? 'PASS ' : 'FAIL ') + line)
  }

  push(de.scrollWidth === de.clientWidth, `no horizontal overflow (${de.scrollWidth} <= ${de.clientWidth})`)

  const header = d.querySelector('header')
  if (mobile) {
    const headerHeight = header?.getBoundingClientRect().height
    push(headerHeight === 48, `mobile header one-line (h=${headerHeight ?? 'n/a'}px)`)
    push(header && header.scrollWidth <= header.clientWidth, 'mobile header no internal overflow')

    const tabs = d.querySelector('[data-testid="bottom-tabs"]')
    push(
      tabs && W.getComputedStyle(tabs).position === 'fixed' && tabs.getBoundingClientRect().bottom === W.innerHeight,
      'fixed bottom navigation',
    )
    const account = q(frame, '[data-testid="account-menu-mobile"]')?.getBoundingClientRect()
    push(account && account.width >= 40 && account.height >= 40, 'account menu hit target at least 40px')
    const tabLinks = [...(tabs ? tabs.querySelectorAll('a') : [])]
    push(tabLinks.length === 4, `4 bottom tabs (${tabLinks.length})`)
    let tabSizesValid = true
    for (const link of tabLinks) {
      const rect = link.getBoundingClientRect()
      const label = link.querySelector('span:not(.sr-only)')
      const fontSize = label ? W.parseFloat(W.getComputedStyle(label).fontSize) : 0
      tabSizesValid &&= rect.width >= 40 && rect.height >= 40 && fontSize >= 12
    }
    push(tabSizesValid, 'tab targets >=40px and labels >=12px')
  } else {
    const sidebar = d.querySelector('[data-testid="sidebar-nav"]')
    push(sidebar && sidebar.offsetParent !== null, 'desktop sidebar visible')
    push(q(frame, '[data-testid="header-node-status"]')?.textContent.includes('qa-node'), 'desktop node status visible')
  }
  return { ok: okAll.every(Boolean), lines }
}

function runGateLayoutChecks() {
  try {
    const results = [gateLayoutReport(FRAME_390), gateLayoutReport($('frame-360')), gateLayoutReport($('frame-desk'))]
    $('layout-detail').textContent = results.map((r) => r.lines.join(' | ')).join('\n')
    mark(
      'layout-status',
      results.every((r) => r.ok),
      results.every((r) => r.ok) ? 'layout ok' : 'layout FAIL',
    )
  } catch (error) {
    mark('layout-status', false, 'layout FAIL: ' + error.message)
  }
}

/** Mirror the session into the sibling frames, then assert the shell layout. */
async function runShellLayoutChecks() {
  try {
    for (const id of ['frame-360', 'frame-desk']) {
      const frame = $(id)
      if (!q(frame, '[data-testid="sidebar-nav"], [data-testid="bottom-tabs"]')) {
        const reloaded = new Promise((resolvePromise) => frame.addEventListener('load', resolvePromise, { once: true }))
        win(frame).location.reload()
        await reloaded
      }
    }
    await waitFor(
      () => q($('frame-360'), '[data-testid="bottom-tabs"]') && q($('frame-desk'), '[data-testid="sidebar-nav"]'),
      Boolean,
    )
    await waitFor(
      () => q($('frame-desk'), '[data-testid="header-node-status"]')?.textContent.includes('qa-node'),
      Boolean,
    )
    const mobile390 = shellLayoutReport(FRAME_390, true)
    const mobile360 = shellLayoutReport($('frame-360'), true)
    const desk = shellLayoutReport($('frame-desk'), false)
    const all = [mobile390, mobile360, desk]
    $('layout-detail').textContent = [
      '390: ' + mobile390.lines.join(' | '),
      '360: ' + mobile360.lines.join(' | '),
      'desktop: ' + desk.lines.join(' | '),
    ].join('\n')
    mark(
      'shell-layout-status',
      all.every((r) => r.ok),
      all.every((r) => r.ok) ? 'shell layout ok' : 'shell layout FAIL',
    )
  } catch (error) {
    mark('shell-layout-status', false, 'shell layout FAIL: ' + error.message)
  }
}

function isVisible(element) {
  const rect = element?.getBoundingClientRect()
  return (
    rect?.width > 0 && rect.height > 0 && element.checkVisibility({ opacityProperty: true, visibilityProperty: true })
  )
}

async function assertWordmark(frame, brandSelector, theme) {
  const root = doc(frame).documentElement
  const source = new URL(`/clickvibe-logo-${theme}.svg`, root.baseURI).href
  return waitFor(function loadedWordmark() {
    const logos = q(frame, brandSelector)?.querySelectorAll('img')
    const image = logos?.[0]
    if (
      root.dataset.theme === theme &&
      root.classList.contains('dark') === (theme === 'dark') &&
      logos?.length === 1 &&
      isVisible(image) &&
      image.complete &&
      image.naturalWidth > 0 &&
      image.currentSrc === source &&
      image.alt === 'ClickVibe' &&
      !image.closest('[aria-hidden="true"], [inert]')
    ) {
      return image
    }
    return null
  }, Boolean)
}

async function runBrandChecks() {
  let context = ''
  try {
    for (const frame of frames) {
      const mobile = frame !== $('frame-desk')
      const brandSelector = mobile ? '[data-testid="shell-wordmark-mobile"]' : '[data-testid="shell-wordmark"]'
      const themeSelectId = mobile ? 'theme-select-mobile' : 'theme-select-sidebar'
      const select = q(frame, `[data-testid="${themeSelectId}"]`)
      const W = win(frame)
      const pickTheme = (theme) => {
        select.value = theme
        select.dispatchEvent(new W.Event('change', { bubbles: true }))
      }
      const checkTheme = (theme, phase) => {
        context = `${W.innerWidth}px ${phase}`
        pickTheme(theme)
        return assertWordmark(frame, brandSelector, theme)
      }
      await checkTheme('light', 'light logo')
      const darkImage = await checkTheme('dark', 'dark logo')

      context = `${W.innerWidth}px image-error fallback`
      const brand = q(frame, brandSelector)
      const before = brand.getBoundingClientRect()
      // Exercise the mounted React image error handler without a network error in the QA report.
      darkImage.dispatchEvent(new W.Event('error'))
      await waitFor(() => {
        const fallback = brand.firstElementChild
        return fallback?.tagName === 'SPAN' && fallback.textContent === 'ClickVibe' && isVisible(fallback)
      }, Boolean)
      const after = brand.getBoundingClientRect()
      if (before.width !== after.width || before.height !== after.height || brand.scrollWidth > brand.clientWidth) {
        throw new Error('fallback does not fit the original wordmark slot')
      }
      const layout = shellLayoutReport(frame, mobile)
      if (!layout.ok) throw new Error(layout.lines.filter((line) => line.startsWith('FAIL')).join(' | '))
      if (!mobile) {
        const subtitle = q(frame, '[data-testid="shell-subtitle"]')
        if (subtitle?.textContent !== 'Web Console' || !isVisible(subtitle)) {
          throw new Error('missing visible Web Console subtitle')
        }
      }
      await checkTheme('light', 'logo recovery')
    }
    mark('brand-status', true, 'brand ok')
  } catch (error) {
    mark('brand-status', false, `brand FAIL: ${context} ${error.message}`)
  }
}

// Buffer the fixture's finite wire SSE response before presenting the bytes
// as an open stream. This keeps expected frame navigation and sign-out from
// aborting Chromium requests while exercising cookie transport and parsing.
function installStreamWrapper() {
  const W = win(FRAME_390)
  const originalFetch = W.fetch.bind(W)
  W.fetch = async (input, init) => {
    const url = new URL(String(input), W.location.origin)
    if (url.pathname !== '/api/v1/events/stream') return originalFetch(input, init)
    const headers = new W.Headers(init?.headers)
    headers.set('X-QA-Finite-Stream', '1')
    const response = await originalFetch(input, { ...init, headers })
    if (!response.ok) return response
    const bytes = new Uint8Array(await response.arrayBuffer())
    const body = new W.ReadableStream({
      start(controller) {
        controller.enqueue(bytes)
      },
    })
    return new W.Response(body, { status: response.status, headers: response.headers })
  }
}

async function flowLogin() {
  try {
    await waitFor(() => q(FRAME_390, '[data-testid="auth-password"]'), Boolean)
    typeInto(FRAME_390, '[data-testid="auth-username"]', FIXTURE_USERNAME)
    typeInto(FRAME_390, '[data-testid="auth-password"]', FIXTURE_PASSWORD)
    clickIn(FRAME_390, '[data-testid="sign-in"]')
    await waitFor(() => q(FRAME_390, '[data-testid="account-menu-mobile"]'), Boolean)
    if (!(await authStatus()).authenticated) throw new Error('Session was not authenticated')
    mark('auth-status', true, 'logged in')
    // Kick off the shell assertions that depend on the session being ready.
    void flowNodeStatus()
    void flowStreamLive()
    await runShellLayoutChecks()
  } catch (error) {
    mark('auth-status', false, 'login FAIL: ' + error.message)
  }
}

async function flowNodeStatus() {
  try {
    const nodeId = await waitFor(
      () => q(FRAME_390, '[data-testid="node-card"] [data-testid="node-id"]')?.textContent ?? null,
      Boolean,
    )
    const version = q(FRAME_390, '[data-testid="node-card"] [data-testid="node-version"]')?.textContent ?? ''
    const slots = q(FRAME_390, '[data-testid="node-card"] [data-testid="node-slots-usage"]')?.textContent ?? ''
    const ok = nodeId === 'qa-node' && version === 'v9.9.9-qa' && slots.startsWith('1/3')
    mark('node-status', ok, ok ? 'node ok' : `node FAIL: ${nodeId} ${version} ${slots}`)
  } catch (error) {
    mark('node-status', false, 'node FAIL: ' + error.message)
  }
}

async function flowStreamLive() {
  try {
    await waitFor(
      () => q(FRAME_390, '[data-testid="stream-status"]')?.getAttribute('data-state') ?? null,
      (state) => state === 'live',
    )
    mark('stream-status', true, 'stream live')
  } catch (error) {
    const state = q(FRAME_390, '[data-testid="stream-status"]')?.getAttribute('data-state')
    mark('stream-status', false, 'stream FAIL: state=' + state + ' ' + error.message)
  }
}

async function flowRequests() {
  try {
    const recorded = await fetch('/qa/requests').then((r) => r.json())
    const realRequests = recorded.requests.filter((entry) => entry.path.startsWith('/api/v1/'))
    // Every section the tabs visit must have issued its authenticated GET:
    // node snapshot, live tasks snapshot, the default stats window and the
    // selected repository's hot-override config.
    const required = [
      '/api/v1/node/info',
      '/api/v1/tasks',
      '/api/v1/stats?range=7d',
      '/api/v1/repos/ai-daming/clickvibe/config',
    ]
    const problems = []
    for (const entry of realRequests) {
      if (entry.method !== 'GET') problems.push('non-GET ' + entry.method + ' ' + entry.path)
      if (!hasSession(entry)) problems.push('missing cookie authentication on ' + entry.path)
      if (!required.includes(entry.path) && entry.path !== '/api/v1/events/stream')
        problems.push('unexpected API path ' + entry.path)
    }
    for (const path of required) {
      if (!realRequests.some((entry) => entry.path === path)) problems.push('missing authenticated GET ' + path)
    }
    if (!realRequests.some((entry) => entry.path === '/api/v1/events/stream')) problems.push('stream was not requested')
    mark(
      'requests-status',
      problems.length === 0,
      problems.length === 0 ? 'requests ok' : 'requests FAIL: ' + problems.join('; '),
    )
  } catch (error) {
    mark('requests-status', false, 'requests FAIL: ' + error.message)
  }
}

const routes = ['tasks', 'attention', 'settings', 'stats']

const ROUTE_ASSERTS = {
  tasks: { testid: 'tasks-page', heading: 'Tasks', ready: 'tasks-empty' },
  attention: { testid: 'attention-page', heading: 'Attention', ready: 'attention-empty' },
  settings: { testid: 'settings-page', heading: 'Settings', ready: 'repo-config-editor' },
  stats: { testid: 'stats-page', heading: 'Stats', ready: 'stats-tokens-total' },
}

async function assertRoute(route) {
  const expected = ROUTE_ASSERTS[route]
  const selector = '[data-testid="' + expected.testid + '"] h1'
  await waitFor(
    () =>
      win(FRAME_390).location.pathname === '/' + route &&
      q(FRAME_390, selector)?.textContent === expected.heading &&
      q(FRAME_390, '[data-testid="stream-status"][data-state="live"]') &&
      q(FRAME_390, '[data-testid="' + expected.ready + '"]') &&
      q(FRAME_390, 'nav[data-testid="bottom-tabs"] a[aria-current="page"]')?.pathname === '/' + route,
    Boolean,
  )
}

async function flowTabs() {
  try {
    for (const route of routes) {
      const selector = '[data-testid="bottom-tabs"] a[href="/' + route + '"]'
      const link = q(FRAME_390, selector)
      link.focus()
      if (doc(FRAME_390).activeElement !== link || link.tabIndex < 0)
        throw new Error(route + ' cannot receive keyboard focus')
      clickIn(FRAME_390, selector)
      await assertRoute(route)
    }
    mark('tabs-status', true, 'all four tabs focus and navigate')
  } catch (error) {
    mark('tabs-status', false, error.message)
  }
}

async function flowDirectRoutes() {
  try {
    for (const route of routes) {
      const previous = doc(FRAME_390)
      win(FRAME_390).location.href = '/' + route
      await waitFor(() => doc(FRAME_390) !== previous, Boolean)
      await assertRoute(route)
    }
    mark('route-status', true, 'all four direct routes ok')
  } catch (error) {
    mark('route-status', false, 'direct route FAIL: ' + error.message)
  }
}

async function flowReload() {
  try {
    const before = await fetch('/qa/requests').then((res) => res.json())
    for (const route of routes) {
      const selector = '[data-testid="bottom-tabs"] a[href="/' + route + '"]'
      clickIn(FRAME_390, selector)
      await assertRoute(route)
      const previous = doc(FRAME_390)
      win(FRAME_390).location.reload()
      await waitFor(() => doc(FRAME_390) !== previous, Boolean)
      await assertRoute(route)
    }
    const after = await fetch('/qa/requests').then((res) => res.json())
    const verifications = after.requests
      .slice(before.requests.length)
      .filter((entry) => entry.path === '/api/v1/node/info' && entry.method === 'GET' && hasSession(entry))
    if (verifications.length !== routes.length) throw new Error('Expected one authenticated node GET per reload')
    mark('reload-status', true, 'reload verified cookie session')
  } catch (error) {
    mark('reload-status', false, 'reload FAIL: ' + error.message)
  }
}

async function flowLogout() {
  try {
    clickIn(FRAME_390, '[data-testid="account-menu-mobile"]')
    await waitFor(() => q(FRAME_390, '[data-testid="logout-mobile"]'), Boolean)
    clickIn(FRAME_390, '[data-testid="logout-mobile"]')
    await waitFor(() => q(FRAME_390, '[data-testid="login-gate"]')?.textContent ?? null, Boolean)
    const cleared = !(await authStatus()).authenticated
    mark('auth-status', cleared, cleared ? 'logged out' : 'logout FAIL: cookie still authenticates')
    if (cleared) mark('logout-status', true, 'logout cleared credential')
  } catch (error) {
    mark('auth-status', false, 'logout FAIL: ' + error.message)
  }
}

$('btn-login').addEventListener('click', () => {
  void flowLogin()
})
$('btn-brand').addEventListener('click', () => {
  void runBrandChecks()
})
$('btn-requests').addEventListener('click', () => {
  void flowRequests()
})
$('btn-tabs').addEventListener('click', () => {
  void flowTabs()
})
$('btn-direct').addEventListener('click', () => {
  void flowDirectRoutes()
})
$('btn-reload').addEventListener('click', () => {
  void flowReload()
})
$('btn-logout').addEventListener('click', () => {
  void flowLogout()
})

FRAME_390.addEventListener('load', installStreamWrapper)

const frames = [FRAME_390, $('frame-360'), $('frame-desk')]
void waitFor(() => frames.every((frame) => q(frame, '[data-testid="login-gate"]')), Boolean)
  .then(() => {
    runGateLayoutChecks()
    $('harness-ready').textContent = 'ready'
  })
  .catch((error) => {
    $('harness-ready').textContent = error.message
  })
