import { describe, expect, it } from 'vitest'
import { buildConsoleRoute, parseConsoleRoute, sameSystemRoute, type ConsoleRoute } from './consoleRoute'

describe('console route contract', () => {
  const routes: [string, Exclude<ConsoleRoute, { kind: 'invalid' }>][] = [
    ['/', { kind: 'root' }],
    ['/projects/demo', { kind: 'project', project: 'demo', page: 'home' }],
    ['/projects/demo/workbench', { kind: 'project', project: 'demo', page: 'workbench' }],
    ['/projects/demo/chats', { kind: 'project', project: 'demo', page: 'chats' }],
    ['/projects/demo/issues', { kind: 'project', project: 'demo', page: 'issues', view: 'list' }],
    ['/projects/demo/issues?view=graph', { kind: 'project', project: 'demo', page: 'issues', view: 'graph' }],
    ['/projects/demo/chats/42', { kind: 'project', project: 'demo', page: 'chat', chatId: '42' }],
    ['/projects/demo/issues/42', { kind: 'project', project: 'demo', page: 'issue', issueId: '42' }],
    ['/projects/a%2Fb/chats/%E9%9C%80%20%2F%3F%23%2B%25',
      { kind: 'project', project: 'a/b', page: 'chat', chatId: '需 /?#+%' }],
    ['/projects/%2F/issues/%252F', { kind: 'project', project: '/', page: 'issue', issueId: '%2F' }],
    ['/system', { kind: 'system-root' }],
    ['/system?project=demo', { kind: 'system-root', project: 'demo' }],
    ['/system/logs?project=%E9%A1%B9%E7%9B%AE+%2B%2F',
      { kind: 'system', page: 'logs', project: '项目 +/' }],
  ]
  for (const page of ['todo', 'queue', 'config', 'logs', 'usage', 'storage'] as const) {
    routes.push(['/projects/demo/' + page, { kind: 'project', project: 'demo', page }])
  }
  for (const page of [
    'overview', 'runtime', 'runner-team', 'project-runtime', 'channels', 'audit',
    'posts', 'logs', 'storage', 'usage', 'runner-config', 'rules',
  ] as const) {
    routes.push(['/system/' + page, { kind: 'system', page }])
  }

  it.each(routes)('parses and builds %s', (href, route) => {
    const { pathname, search } = new URL(href, 'https://console.example')
    expect(parseConsoleRoute(pathname, search)).toEqual(route)
    expect(buildConsoleRoute(route)).toBe(href)
  })

  it('limits each query parameter to its owning route', () => {
    expect(parseConsoleRoute('/', '?project=old&issue=42')).toEqual({ kind: 'root' })
    expect(parseConsoleRoute('/projects/demo', '?project=old')).toEqual({
      kind: 'project', project: 'demo', page: 'home',
    })
    expect(parseConsoleRoute('/projects/demo/issues', '?view=unknown')).toEqual({
      kind: 'project', project: 'demo', page: 'issues', view: 'list',
    })
    expect(parseConsoleRoute('/projects/demo/issues/42', '?view=graph')).toEqual({
      kind: 'project', project: 'demo', page: 'issue', issueId: '42',
    })
    expect(parseConsoleRoute('/system/usage', '?project=&view=graph')).toEqual({
      kind: 'system', page: 'usage',
    })
    expect(buildConsoleRoute({ kind: 'system', page: 'usage', project: '' })).toBe('/system/usage')
  })

  it('matches route names after segment decoding, as the server does', () => {
    expect(parseConsoleRoute('/%73ystem/runner%2Dconfig')).toEqual({
      kind: 'system', page: 'runner-config',
    })
  })

  it('compares system route identity by decoded page and project, not raw query text (#1135)', () => {
    const live = parseConsoleRoute('/system/logs', '?project=a%20b&team=x')
    expect(sameSystemRoute(live, 'logs', 'a b')).toBe(true)
    expect(sameSystemRoute(live, 'logs', 'a b ')).toBe(false)
    expect(sameSystemRoute(live, 'usage', 'a b')).toBe(false)
    expect(sameSystemRoute(live, 'logs', '')).toBe(false)
    expect(sameSystemRoute(parseConsoleRoute('/system', '?project=a+b'), undefined, 'a b')).toBe(true)
    expect(sameSystemRoute(parseConsoleRoute('/projects/demo', ''), 'logs', 'a b')).toBe(false)
  })

  it.each([
    '', 'projects/demo', '/app', '/projects', '/projects/', '/projects//issues',
    '/projects/demo/unknown', '/projects/demo/queue/42', '/projects/demo/chats/',
    '/projects/demo/chats/42/extra', '/system/', '/system/unknown', '/system/rules/extra',
    '//system', '/projects/..', '/projects/%2e', '/projects/a%2F..', '/projects/demo/issues/%00',
    '/projects/demo/chats/%', '/projects/demo/chats/%FF', '/projects/demo?view=graph',
  ])('classifies %j as invalid and keeps its pathname', (pathname) => {
    expect(parseConsoleRoute(pathname)).toEqual({ kind: 'invalid', pathname })
  })

  it('rejects building a route from invalid identity segments', () => {
    expect(() => buildConsoleRoute({ kind: 'project', project: '', page: 'home' })).toThrow(TypeError)
    expect(() => buildConsoleRoute({
      kind: 'project', project: 'demo', page: 'chat', chatId: 'a/..',
    })).toThrow(TypeError)
  })
})
