import ReactMarkdown from 'react-markdown'
import type { Components } from 'react-markdown'
import type { Content, Root } from 'mdast'

// OpsPostMarkdown renders a board post body (issue #652) on top of the
// existing react-markdown dependency. It is the safety boundary for board
// content and deliberately differs from SafeMarkdown (used for chat) so
// chat rendering stays unchanged:
// - no rehype-raw, no dangerouslySetInnerHTML;
// - raw HTML degrades to literal text nodes, so the original markup stays
//   readable and inert;
// - links are limited to http:, https: and mailto:, and unsafe links render
//   as plain text with no href at all;
// - images never become <img> elements, so external images never load;
// - whitespace-pre-wrap keeps line breaks in historical plain-text posts
//   visible while Markdown paragraphs, lists and headings still render;
// - malformed Markdown (unclosed fences, stray emphasis/link syntax) is
//   left as readable text by remark's parser instead of throwing.

// remark plugin: replace raw HTML nodes with text. Block-level HTML becomes a
// paragraph so it remains visible; inline HTML becomes an inline text node.
function remarkRawHtmlAsText() {
  const replace = (node: Root | Content): void => {
    if (!('children' in node) || !Array.isArray(node.children)) return
    const next: Content[] = []
    for (const child of node.children as Content[]) {
      if (child.type === 'html') {
        const text = { type: 'text' as const, value: child.value }
        if (node.type === 'root' || node.type === 'blockquote' || node.type === 'listItem') {
          next.push({ type: 'paragraph', children: [text] })
        } else {
          next.push(text)
        }
        continue
      }
      if ('children' in child) replace(child)
      next.push(child)
    }
    ;(node as { children: Content[] }).children = next
  }
  return (tree: Root) => {
    replace(tree)
  }
}

const SAFE_URL = /^(?:https?:\/\/|mailto:)/i

// safeUrl accepts only the allowlisted protocols. Leading/trailing whitespace
// is trimmed, but control characters inside the URL cannot smuggle a scheme
// before the match because the pattern is anchored at the start.
function safeUrl(url: string | null | undefined): string {
  if (!url) return ''
  const trimmed = url.trim()
  if (/[\u0000-\u001f\u007f]/.test(trimmed)) return ''
  return SAFE_URL.test(trimmed) ? trimmed : ''
}

const components: Components = {
  ul: ({ children }) => <ul className="my-1 ml-5 list-disc space-y-1">{children}</ul>,
  ol: ({ children }) => <ol className="my-1 ml-5 list-decimal space-y-1">{children}</ol>,
  blockquote: ({ children }) => (
    <blockquote className="my-1 border-l-2 border-line pl-2 text-inkMuted">{children}</blockquote>
  ),
  a: ({ href, title, children }) => {
    const url = safeUrl(href)
    if (!url) return <span>{children}</span>
    return (
      <a href={url} title={title} target="_blank" rel="noopener noreferrer">
        {children}
      </a>
    )
  },
  img: ({ alt }) => (alt ? <span>{alt}</span> : null),
}

const remarkPlugins = [remarkRawHtmlAsText]

export default function OpsPostMarkdown({ text }: { text: string }) {
  return (
    <div className="ops-post-markdown max-w-none space-y-2 whitespace-pre-wrap break-words [&_a]:text-accent [&_a]:underline [&_code]:rounded [&_code]:bg-surface [&_code]:px-1 [&_h1]:text-base [&_h1]:font-semibold [&_h2]:text-base [&_h2]:font-semibold [&_h3]:font-semibold [&_h4]:font-semibold [&_p]:my-1 [&_pre]:overflow-x-auto [&_pre]:whitespace-pre [&_pre]:rounded [&_pre]:bg-surface [&_pre]:p-2 [&_pre]:text-xs [&_pre>code]:bg-transparent [&_pre>code]:p-0">
      <ReactMarkdown
        remarkPlugins={remarkPlugins}
        components={components}
        urlTransform={(url) => safeUrl(url)}
      >
        {text}
      </ReactMarkdown>
    </div>
  )
}
