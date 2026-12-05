import { renderToStaticMarkup } from 'react-dom/server'
import { expect, it } from 'vitest'
import { RunLogPanel } from './run-log-panel'
import { RunMarkdown } from './run-markdown'

it('exposes the log views and a single keyboard-focusable scroll region', () => {
  const html = renderToStaticMarkup(<RunLogPanel taskId="task" runId={1} />)
  expect(html).toContain('role="group" aria-label="Run log view"')
  expect(html.match(/aria-controls="[^"]+"/g)).toHaveLength(3)
  expect(html.match(/aria-pressed="true"/g)).toHaveLength(1)
  expect(html).toContain('>Trace</button>')
  expect(html).toContain('>NDJSON</button>')
  expect(html).toContain('>Prompt</button>')
  expect(html.match(/data-testid="run-log-scroll"/g)).toHaveLength(1)
  expect(html).toContain('role="region" aria-label="Run log Trace" tabindex="0"')
})

it('renders Markdown without raw HTML, images or unsafe URLs', () => {
  const html = renderToStaticMarkup(
    <RunMarkdown>
      {[
        '# Run prompt',
        '<script>bad()</script>',
        '[unsafe](javascript:alert%281%29)',
        '![tracking](https://example.com/pixel.png)',
        '[documentation](https://example.com/)',
        '**bold**',
      ].join('\n\n')}
    </RunMarkdown>,
  )
  expect(html).toContain('>Run prompt</h1>')
  expect(html).toContain('>bold</span>')
  expect(html).not.toContain('<script')
  expect(html).not.toContain('javascript:')
  expect(html).not.toContain('pixel.png')
  expect(html).toContain('>documentation</button>')
})
