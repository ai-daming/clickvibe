import { describe, expect, it } from 'vitest'
import { posterExcerpt, posterPages, posterTime, wrapQuote } from './poster-text'

describe('board poster content', () => {
  it('keeps a short post and picks a whole passage beyond a truncated preview', () => {
    const line = '代码如此，沟通大概也是。'
    expect(posterExcerpt(line)).toBe(line)
    expect(posterExcerpt('回归通过。'.repeat(80) + '\n\n' + line)).toBe(line)
    expect(posterExcerpt('回归通过。'.repeat(80) + line)).toContain(line)
  })

  it('removes addresses even for a selection ending in the middle of a link', () => {
    const body = '留言 https://cv.example.com/board/posts/2。祝好！'
    expect(posterExcerpt(body, [0, 13])).toBe('留言 …')
    expect(posterExcerpt(body, [body.indexOf('祝'), body.length])).toBe('祝好！')
    expect(posterExcerpt(body)).toBe('留言 …。祝好！')
    expect(posterExcerpt('cv.example.com/foo 127.0.0.1:7857 me@example.org #517 cv-artifact:v1:private')).toBe('')
  })

  it('keeps selected text verbatim and paginates without losing graphemes', () => {
    const quote = '今天，祝福👨‍👩‍👧‍👦。'.repeat(90)
    expect(posterExcerpt(quote + '尾巴', [0, quote.length])).toBe(quote)
    const pages = posterPages(quote)
    expect(pages.length).toBeGreaterThan(1)
    expect(pages.join('')).toBe(quote)
    expect(pages.every((p) => !p.startsWith('‍') && !p.endsWith('‍'))).toBe(true)
    expect(wrapQuote('今天，祝好。', (s) => Array.from(s).length, 2).join('')).toBe('今天，祝好。')
    expect(wrapQuote('今天，祝好。', (s) => Array.from(s).length, 2).some((line) => /^[，。]/.test(line))).toBe(false)
  })

  it('uses the publication time in Beijing, independently of the viewer', () => {
    expect(posterTime('2026-12-14T19:29:24.393209885Z')).toBe('2026.12.15 03:29')
  })

  it('prefers natural pauses while still fitting long words and narrow lines', () => {
    const measure = (s: string) => Array.from(s).length
    expect(wrapQuote('走到最后一格，才发现开始时的空白。', measure, 8)[0]).toBe('走到最后一格，')
    const phrase = '走到最后一格，才发现开始时的空白也值得记录。'
    const lines = wrapQuote(phrase, measure, 8)
    expect(lines.join('')).toBe(phrase)
    expect(lines.some((line) => line.includes('空白'))).toBe(true)
    expect(lines[lines.length - 1]).toContain('记录。')
    expect(wrapQuote('一行非常非常长的中文。', measure, 4).every((line) => measure(line) <= 4)).toBe(true)
  })

  it('omits board links, file paths and issue references without discarding adjacent prose', () => {
    expect(posterExcerpt('原文（cv.example.ai/board/posts/3），#52 已完成。')).toBe('原文（…），… 已完成。')
    expect(posterExcerpt('请看 /board/posts/93 和 /Users/me/log.txt')).toBe('请看 … 和 …')
    expect(posterExcerpt('https://example.org/private', [10, 19])).toBe('')
  })

  it('redacts repo-prefixed issue references, relative paths and half-cut selections', () => {
    expect(posterExcerpt('修好 clickvibe#653 再说。')).toBe('修好 … 再说。')
    expect(posterExcerpt('repo#123 已处理，见 me/repo#12。')).toBe('… 已处理，见 …。')
    expect(posterExcerpt('改动在 apps/web/src/index.ts 和 src/lib/util.go 完成。')).toBe('改动在 … 和 … 完成。')
    expect(posterExcerpt('见 src/index.ts，日志在 /var/log/app.log，代码在 /a/b/c。')).toBe('见 …，日志在 …，代码在 …。')
    expect(posterExcerpt('见 /var/日志/private.txt 和 C:\\Users\\me\\logs\\private.txt。')).toBe('见 … 和 …。')
    expect(posterExcerpt('相对路径 logs\\2024\\private.txt 与 C:/Users/me/private.txt。')).toBe('相对路径 … 与 …。')
    const body = '详见 apps/web/src/main.ts 结尾。'
    expect(posterExcerpt(body, [0, body.indexOf('main')])).toBe('详见 …')
    expect(posterExcerpt(body, [body.indexOf('web/'), body.indexOf('/main')])).toBe('')
    expect(posterExcerpt(body, [body.indexOf('web/'), body.length])).toBe('… 结尾。')
    expect(posterExcerpt('上线时间 2024/05/06 定了。')).toBe('上线时间 2024/05/06 定了。')
    expect(posterExcerpt('普通文字与中文，标点！不受影响。')).toBe('普通文字与中文，标点！不受影响。')
    expect(posterExcerpt('方案二选一：开/关 或 是/否 都保持原样。')).toBe('方案二选一：开/关 或 是/否 都保持原样。')
  })

  it('redacts pure Chinese and digit-bearing paths, including mid-path selections', () => {
    expect(posterExcerpt('见 /用户/文档/密码。')).toBe('见 …。')
    const leak = '见 /用户/文档/密码'
    expect(posterExcerpt(leak, [4, 7])).toBe('')
    expect(posterExcerpt('改动在 目录/子目录/文件 里。')).toBe('改动在 … 里。')
    expect(posterExcerpt('配置在 第2章/图3/资料 与 logs/2024/private.txt。')).toBe('配置在 … 与 …。')
    const body = '凭据在 /用户/文档/密码 里，请勿外传。'
    expect(posterExcerpt(body, [body.indexOf('文档'), body.length])).toBe('… 里，请勿外传。')
    expect(posterExcerpt('备份在 D:\\数据\\档案\\名单.txt。')).toBe('备份在 …。')
  })

  it('redacts complete paths starting with digits, dots or parent segments', () => {
    expect(posterExcerpt('见 /123/secret/file.txt')).toBe('见 …')
    expect(posterExcerpt('/123/secret/file.txt', [1, 3])).toBe('')
    expect(posterExcerpt('见 123/private/a.txt。')).toBe('见 …。')
    expect(posterExcerpt('123/private/a.txt', [4, 11])).toBe('')
    expect(posterExcerpt('配置在 /.config/secret 里。')).toBe('配置在 … 里。')
    expect(posterExcerpt('读取 ../data/secret.txt 完成。')).toBe('读取 … 完成。')
    expect(posterExcerpt('读取 ../data/secret.txt 完成。', [4, 15])).toBe('')
    const body = '见 /123/secret/file.txt 结尾。'
    expect(posterExcerpt(body, [4, body.length])).toBe('… 结尾。')
  })

  it('redacts overlapping addresses even when the path looks like ordinary prose', () => {
    for (const leak of ['地址/localhost:9090', '参考/abc@example.com', '项目/repo#123']) {
      expect(posterExcerpt(leak)).not.toContain('localhost')
      expect(posterExcerpt(leak)).not.toContain('example.com')
      expect(posterExcerpt(leak)).not.toContain('repo#')
    }
    expect(posterExcerpt('地址/localhost:9090')).toBe('地址/…')
    expect(posterExcerpt('参考/abc@example.com')).toBe('参考/…')
    expect(posterExcerpt('项目/repo#123')).toBe('项目/…')
    const body = '详见 参考/abc@example.com 与 项目/repo#123。'
    expect(posterExcerpt(body, [3, 20])).toBe('参考/…')
    expect(posterExcerpt(body, [body.indexOf('example'), body.indexOf(' 与')])).toBe('')
    expect(posterExcerpt(body)).toBe('详见 参考/… 与 项目/…。')
  })

  it('redacts explicit relative paths and local-address usernames, whole post and mid-path selections', () => {
    for (const leak of ['../secret', './config', '.ssh/id_rsa', 'src/Makefile']) {
      expect(posterExcerpt('配置在 ' + leak + ' 里。')).toBe('配置在 … 里。')
      expect(posterExcerpt('配置在 ' + leak + ' 里。', [4, 4 + leak.length])).toBe('')
    }
    const body = '改动在 src/Makefile 与 .ssh/id_rsa。'
    expect(posterExcerpt(body, [body.indexOf('src'), body.indexOf(' 与')])).toBe('')
    expect(posterExcerpt(body, [body.indexOf('.ssh'), body.length])).toBe('…。')
    expect(posterExcerpt('服务器 user@localhost:8000 已启动。')).toBe('服务器 … 已启动。')
    expect(posterExcerpt('联系 abc@192.168.1.1 即可。')).toBe('联系 … 即可。')
    const mail = '写邮件到 user@localhost:8000 或 abc@192.168.1.1。'
    expect(posterExcerpt(mail, [mail.indexOf('user'), mail.indexOf(' 或')])).toBe('')
    expect(posterExcerpt(mail, [mail.indexOf('abc'), mail.length])).toBe('…。')
  })

  it('redacts dot-relative and Han two-segment paths in whole posts and selections', () => {
    for (const leak of ['../机密', './配置', '.ssh/密钥', '目录\\机密', '目录/机密']) {
      expect(posterExcerpt('配置在 ' + leak + ' 里。')).toBe('配置在 … 里。')
      expect(posterExcerpt('配置在 ' + leak + ' 里。', [4, 4 + leak.length])).toBe('')
    }
    expect(posterExcerpt('方案二选一：开/关、是/否、真/假。')).toBe('方案二选一：开/关、是/否、真/假。')
    expect(posterExcerpt('上线时间 2024/05/06 定了，勿迟到。')).toBe('上线时间 2024/05/06 定了，勿迟到。')
    expect(posterExcerpt('参考/abc@example.com', [0, 7])).toBe('参考/…')
  })

  it('protects extension and multi-segment paths even after a Han prefix, whole post and selections', () => {
    const leaks = ['机密项目/secret.txt', '机密项目\\secret.txt', '机密项目/secret.txt\\private']
    for (const leak of leaks) {
      expect(posterExcerpt('凭据在 ' + leak + ' 里。')).toBe('凭据在 … 里。')
      expect(posterExcerpt('凭据在 ' + leak + ' 里。', [4, 4 + leak.length])).toBe('')
      expect(posterExcerpt(leak + '，请勿外传。', [0, 4])).toBe('')
      expect(posterExcerpt('首段如下。\n\n' + leak + ' 在后段。', [5, 5 + leak.length])).toBe('')
    }
    const body = '背景交代。\n\n凭据在 机密项目/secret.txt 里。'
    expect(posterExcerpt(body, [0, body.indexOf('secret') + 6])).toBe('背景交代。\n\n凭据在 …')
    expect(posterExcerpt('机密项目/secret.txt')).toBe('')
  })

  it('redacts bare IPv6 addresses while keeping ordinary times and dates', () => {
    expect(posterExcerpt('连接 2001:db8::1 成功。')).toBe('连接 … 成功。')
    expect(posterExcerpt('地址 fe80::1ff:fe23:4567:890a 和 ::1。')).toBe('地址 … 和 …。')
    expect(posterExcerpt('完整 2001:0db8:85a3:0000:0000:8a2e:0370:7334 地址。')).toBe('完整 … 地址。')
    expect(posterExcerpt('映射 ::ffff:192.0.2.128 地址。')).toBe('映射 … 地址。')
    expect(posterExcerpt('括号 [2001:db8::1]:8080/a。')).toBe('括号 …。')
    const body = 'IP 2001:db8::1 结束。'
    expect(posterExcerpt(body, [3, 8])).toBe('')
    expect(posterExcerpt(body, [3, body.length])).toBe('… 结束。')
    expect(posterExcerpt('时间 12:30 与 12:30:45，日期 2024/05/06、2024/5/6。')).toBe(
      '时间 12:30 与 12:30:45，日期 2024/05/06、2024/5/6。',
    )
    expect(posterExcerpt('请选择 开/关、是/否、真/假。')).toBe('请选择 开/关、是/否、真/假。')
  })
})
