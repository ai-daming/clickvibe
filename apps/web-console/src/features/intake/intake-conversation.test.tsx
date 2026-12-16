import { renderToString } from 'react-dom/server'
import { describe, expect, it } from 'vitest'
import type { MaterialSummary, Session } from './intake-api'
import { IntakeConversation } from './intake-conversation'
import { HtmlIsolationFrame, isolateHtml, materialKind } from './material-preview'

function baseSession(overrides: Partial<Session> = {}): Session {
  return {
    id: 's1',
    repo: 'acme/app',
    revision: 3,
    status: 'awaiting_confirmation',
    messages: [
      { id: 'm1', role: 'user', text: '帮我修登录问题' },
      {
        id: 'm2',
        role: 'assistant',
        text: '这是第一版规格',
        attachments: [{ id: 'mat_img', name: '标注图.png', content_type: 'image/png' }],
      },
    ],
    actions: ['confirm'],
    ...overrides,
  }
}

function render(session: Session, materials: Record<string, MaterialSummary> = {}) {
  return renderToString(
    <IntakeConversation
      session={session}
      disabled={false}
      materials={materials}
      onAction={() => {}}
      onQuote={() => {}}
      onCorrect={() => {}}
      onSelect={() => {}}
    />,
  )
}

describe('intake conversation rendering', () => {
  it('previews image attachments from the material content endpoint with a zoom action', () => {
    const html = render(baseSession())
    expect(html).toContain('src="/api/v1/intakes/s1/materials/mat_img/content"')
    expect(html).toContain('aria-label="放大查看原图"')
    expect(html).toContain('下载原文件')
  })

  it('offers inline audio playback and video playback with download fallback for media attachments', () => {
    const session = baseSession({
      messages: [
        { id: 'm1', role: 'user', text: '语音说明' },
        {
          id: 'm2',
          role: 'assistant',
          text: '',
          attachments: [
            { id: 'mat_aud', name: '录音.webm', content_type: 'audio/webm' },
            { id: 'mat_vid', name: '录屏.mp4', content_type: 'video/mp4' },
          ],
        },
      ],
    })
    const html = render(session)
    expect(html).toContain('<audio')
    expect(html).toContain('controls')
    expect(html).toContain('src="/api/v1/intakes/s1/materials/mat_aud/content"')
    expect(html).toContain('src="/api/v1/intakes/s1/materials/mat_vid/content"')
    expect((html.match(/下载原文件/g) ?? []).length).toBeGreaterThanOrEqual(2)
  })

  it('marks attachment delivery state and keeps the original downloadable when delivery fails', () => {
    const withAttachment = (attachment: Record<string, unknown>) =>
      baseSession({ messages: [{ id: 'm1', role: 'user', text: '附件', attachments: [attachment as never] }] })
    const failed = render(
      withAttachment({
        id: 'mat_f',
        name: 'f.png',
        content_type: 'image/png',
        delivery_state: 'failed',
        delivered_message_id: 'msg_9',
      }),
    )
    expect(failed).toContain('交付失败')
    expect(failed).toContain('下载原文件')
    const delivered = render(
      withAttachment({
        id: 'mat_d',
        name: 'd.png',
        content_type: 'image/png',
        delivery_state: 'delivered',
        delivered_message_id: 'msg_8',
      }),
    )
    expect(delivered).toContain('已交付')
    expect(delivered).toContain('msg_8')
    expect(render(withAttachment({ id: 'mat_p', name: 'p.png', delivery_state: 'pending' }))).toContain('待交付')
    expect(render(withAttachment({ id: 'mat_u', name: 'u.png', delivery_state: 'unknown' }))).toContain('交付未知')
  })

  it('labels originals, derived copies and display artifacts from the material role', () => {
    const html = render(
      baseSession({
        messages: [
          { id: 'm1', role: 'user', text: '三类件' },
          {
            id: 'm2',
            role: 'assistant',
            text: '',
            attachments: [
              { id: 'mat_o', name: 'a.png', content_type: 'image/png' },
              { id: 'mat_d', name: '解析.md', content_type: 'text/markdown' },
              { id: 'mat_a', name: 'mock.html', content_type: 'text/html' },
            ],
          },
        ],
      }),
      {
        mat_o: { role: 'original', state: 'received' },
        mat_d: { role: 'derived', state: 'ready' },
        mat_a: { role: 'artifact', state: 'ready' },
      },
    )
    expect(html).toContain('原件')
    expect(html).toContain('派生件')
    expect(html).toContain('展示稿')
  })

  it('offers correction on own versions and partial selection on assistant versions', () => {
    const html = render(baseSession())
    expect(html).toContain('data-correct-id="m1"')
    expect(html).toContain('aria-label="更正此版本"')
    expect(html).toContain('data-select-id="m2"')
    expect(html).toContain('aria-label="选择此版本"')
  })

  it('renders sandboxed html previews without same-origin access or referrers', () => {
    const html = renderToString(<HtmlIsolationFrame src="blob:https://console.example/x" title="预览" />)
    expect(html).toContain('sandbox="allow-scripts"')
    expect(html).not.toContain('allow-same-origin')
    expect(html).toContain('referrerPolicy="no-referrer"')
    const session = baseSession({
      messages: [
        { id: 'm1', role: 'user', text: '原型' },
        {
          id: 'm2',
          role: 'assistant',
          text: '',
          attachments: [{ id: 'mat_html', name: '原型.html', content_type: 'text/html' }],
        },
      ],
    })
    expect(render(session)).toContain('隔离打开')
  })

  it('labels markdown previews and falls back to download for unknown types', () => {
    const session = baseSession({
      messages: [
        { id: 'm1', role: 'user', text: '文档' },
        {
          id: 'm2',
          role: 'assistant',
          text: '',
          attachments: [
            { id: 'mat_md', name: '说明.md', content_type: 'text/markdown' },
            { id: 'mat_bin', name: 'data.bin', content_type: 'application/octet-stream' },
          ],
        },
      ],
    })
    const html = render(session)
    expect(html).toContain('查看 Markdown')
    expect(html).toContain('下载原文件')
  })

  it('shows legacy attachments as plain names without material actions', () => {
    const session = baseSession({
      messages: [{ id: 'm1', role: 'user', text: '旧消息', attachments: [{ name: 'legacy.txt' }] }],
    })
    const html = render(session)
    expect(html).toContain('legacy.txt')
    expect(html).not.toContain('/content"')
    expect(html).not.toContain('下载原文件')
  })

  it('surfaces per-file parse state chips including partial failure', () => {
    const html = render(baseSession(), { mat_img: { state: 'partial' } })
    expect(html).toContain('部分失败，可更正')
    expect(html).not.toContain('解析中')
    const parsing = render(baseSession(), { mat_img: { state: 'parsing' } })
    expect(parsing).toContain('解析中')
  })

  it('renders the spec panel with status, summary, question and create-only mode', () => {
    const session = baseSession({
      spec_status: 'question',
      spec_summary: '修复登录超时',
      spec_question: '超时阈值是多少秒？',
      create_only: true,
    })
    const html = render(session)
    expect(html).toContain('等待补充')
    expect(html).toContain('修复登录超时')
    expect(html).toContain('超时阈值是多少秒？')
    expect(html).toContain('请直接在下方输入框补充')
    expect(html).toContain('只建单，不进入实施')
  })

  it('hides the spec panel for legacy sessions without spec fields', () => {
    expect(render(baseSession())).not.toContain('规格摘要')
  })

  it('offers the formal diff approval action and both confirm scopes', () => {
    const html = render(baseSession({ spec_enabled: true, actions: ['confirm', 'approve_issue_edit', 'pause'] }))
    expect(html).toContain('确认正文修改')
    expect(html).toContain('确认并实施')
    expect(html).toContain('只建单')
    expect(html).toContain('暂停')
    expect(html).toContain('data-action-kind="approve_issue_edit"')
  })

  it('offers both execution choices without requiring a design and identifies the Lead', () => {
    const topic = render(
      baseSession({ spec_enabled: false, messages: [{ id: 'm1', role: 'assistant', text: '你想保留编号吗？' }] }),
    )
    expect(topic).toContain('只建单')
    expect(topic).toContain('确认并实施')
    expect(topic).toContain('Lead')
    expect(topic).not.toContain('确认建单')
    expect(render(baseSession({ actions: [] }))).not.toContain('只建单')
    const html = render(baseSession({ status: 'completed', actions: [], spec_status: 'question' }))
    expect(html).toContain('已建单')
    expect(html).not.toContain('已完成')
    expect(render(baseSession({ status: 'completed', spec_status: 'satisfied' }))).toContain('可能已满足')
  })

  it('projects the durable decision ledger and only offers original photos for publication', () => {
    const session = baseSession({
      messages: [
        {
          id: 'm1',
          role: 'assistant',
          text: '草稿',
          attachments: [{ id: 'art', name: '示意.png', content_type: 'image/png' }],
        },
        {
          id: 'm2',
          role: 'user',
          text: '保留布局',
          attachments: [
            { id: 'pic', name: '截图.png', content_type: 'image/png' },
            { id: 'aud', name: '补充.wav', content_type: 'audio/wav' },
          ],
        },
      ],
      decisions: [{ kind: 'decision', basis: 'm2', source_id: 'm1', version: 1, subject: '布局' }],
    })
    const html = render(session, { pic: { role: 'original' }, aud: { role: 'original' }, art: { role: 'artifact' } })
    expect(html).toContain('选择第1版 · 布局')
    expect(html).toContain('允许将截图.png发布到 GitHub')
    expect(html).not.toContain('允许将补充.wav发布到 GitHub')
    expect(html).not.toContain('允许将示意.png发布到 GitHub')
    expect(html).not.toContain('checked=""')
  })

  it('keeps approve_issue_edit clickable on completed sessions while other actions disable', () => {
    const html = renderToString(
      <IntakeConversation
        session={baseSession({ status: 'completed', actions: ['approve_issue_edit', 'confirm'] })}
        disabled={false}
        materials={{}}
        onAction={() => {}}
        onQuote={() => {}}
        onCorrect={() => {}}
        onSelect={() => {}}
      />,
    )
    const approve = html.match(/<button[^>]*data-action-kind="approve_issue_edit"[^>]*>/)?.[0] ?? ''
    const confirm = html.match(/<button[^>]*data-action-kind="confirm"[^>]*>/)?.[0] ?? ''
    expect(approve).not.toBe('')
    expect(approve).not.toMatch(/ disabled=""/)
    expect(confirm).not.toBe('')
    expect(confirm).toMatch(/ disabled=""/)
  })

  it('prefers the server-provided message version when labeling quotes', () => {
    const session = baseSession({
      messages: [
        { id: 'm1', role: 'user', text: '第一轮' },
        { id: 'm2', role: 'assistant', text: '版本一', version: 7 },
        { id: 'm3', role: 'user', text: '改这里', parent_message_id: 'm2' },
      ],
    })
    expect(render(session)).toContain('引用第7版')
  })

  it('labels versions, corrections and partial decisions on each message', () => {
    const session = baseSession({
      messages: [
        { id: 'm1', role: 'user', text: '第一轮', version: 5 },
        {
          id: 'm2',
          role: 'assistant',
          text: '修正后的规格',
          replaces_message_id: 'm1',
          decisions: [{ subject: '深色主题', version: 5, source_id: 'm1' }],
        },
      ],
    })
    const html = render(session)
    expect(html).toContain('第5版')
    expect(html).toContain('更正第5版')
    expect(html).toContain('选择第5版 · 深色主题')
  })

  it('marks quoted parent versions and lets every version be quoted explicitly', () => {
    const session = baseSession({
      messages: [
        { id: 'm1', role: 'user', text: '第一轮' },
        { id: 'm2', role: 'assistant', text: '版本一' },
        { id: 'm3', role: 'user', text: '改这里', parent_message_id: 'm2' },
      ],
    })
    const html = render(session)
    expect(html).toContain('引用第2版')
    expect(html).toContain('data-message-id="m2"')
    expect(html).toContain('aria-label="引用此版本"')
  })

  it('never renders an unsafe issue link', () => {
    expect(render(baseSession({ issue_url: 'javascript:alert(1)' }))).not.toContain('href="javascript:')
    expect(render(baseSession({ issue_url: 'https://github.com/acme/app/issues/12' }))).toContain('查看 Issue')
  })
})

describe('material kind classification', () => {
  it('maps content types onto preview kinds', () => {
    expect(materialKind('image/png')).toBe('image')
    expect(materialKind('audio/webm')).toBe('audio')
    expect(materialKind('video/mp4')).toBe('video')
    expect(materialKind('text/markdown')).toBe('markdown')
    expect(materialKind('text/markdown; charset=utf-8')).toBe('markdown')
    expect(materialKind('text/html')).toBe('html')
    expect(materialKind('application/octet-stream')).toBe('file')
    expect(materialKind('')).toBe('file')
  })

  it('isolates previewed html with a strict CSP that blocks external requests', () => {
    const withHead = isolateHtml('<html><head><title>p</title></head><body><script>alert(1)</script></body></html>')
    expect(withHead).toContain('http-equiv="Content-Security-Policy"')
    expect(withHead).toContain("default-src 'none'")
    expect(withHead.indexOf('Content-Security-Policy')).toBeLessThan(withHead.indexOf('<body>'))
    expect(isolateHtml('<p>no head</p>')).toMatch(/^<meta http-equiv="Content-Security-Policy"/)
    expect(isolateHtml('<html><body>x</body></html>')).toContain('<head>')
  })
})

it('does not offer work or label a settled issue-only conversation as pending design', () => {
  const idle = baseSession({
    status: 'completed',
    actions: [],
    spec_status: 'pending',
    create_only: true,
    spec_summary: '仅建单，未启动实施。',
  })
  const html = render(idle)
  expect(html).toContain('本会话只建单')
  expect(html).not.toContain('待处理')
  expect(html).not.toContain('规格摘要')
  expect(render({ ...idle, unanalyzed_inputs: 1 })).toContain('Lead 正在处理补充')
})
