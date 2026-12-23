import ReactMarkdown from 'react-markdown'
import type { Components } from 'react-markdown'
import type { Content, Root } from 'mdast'
import type { Element, RootContent, Root as HastRoot } from 'hast'

// OpsPostMarkdown renders a board post body (issue #652) on top of the
// existing react-markdown dependency. It is the safety boundary for board
// content and deliberately differs from SafeMarkdown (used for chat) so
// chat rendering stays unchanged:
// - no rehype-raw, no dangerouslySetInnerHTML: react-markdown already
//   escapes raw HTML (block and inline) to literal text by default, so the
//   original markup stays readable and inert;
// - unused link definitions ("[日志]: 完成" on its own line) are rendered
//   back as readable literal text instead of vanishing, including inside
//   blockquotes and list items;
// - ordered lists keep their original start number;
// - links are limited to http:, https: and mailto:, and unsafe links render
//   as plain text with no href at all;
// - images never become <img> elements, so external images never load;
// - the synthetic newlines that remark-rehype inserts between block nodes
//   are stripped, so whitespace-pre-wrap only shows the post's real line
//   breaks (and preserves blank lines);
// - malformed Markdown (unclosed fences, stray emphasis/link syntax) is
//   left as readable text by remark's parser instead of throwing.

function normalizeIdentifier(id: string): string {
  return id.trim().toLowerCase().replace(/\s+/g, ' ')
}

// remark plugin: render link definitions that are never referenced back as
// literal text ("[label]: url"), so standalone status lines like
// "[日志]: 完成" remain readable instead of being consumed silently.
function remarkUnusedDefinitionsAsText() {
  return (tree: Root): void => {
    const used = new Set<string>()
    const collect = (node: Content): void => {
      if (
        (node.type === 'linkReference' || node.type === 'imageReference') &&
        typeof node.identifier === 'string'
      ) {
        used.add(normalizeIdentifier(node.identifier))
      }
      if ('children' in node && Array.isArray(node.children)) {
        for (const child of node.children as Content[]) collect(child)
      }
    }
    const replace = (node: Root | Content): void => {
      if (!('children' in node) || !Array.isArray(node.children)) return
      const children = node.children as Content[]
      for (let i = 0; i < children.length; i++) {
        const child = children[i]
        if (child.type === 'definition' && !used.has(normalizeIdentifier(child.identifier))) {
          let text = `[${child.label ?? child.identifier}]: ${child.url}`
          if (child.title) text += ` "${child.title}"`
          children[i] = { type: 'paragraph', children: [{ type: 'text', value: text }] }
        }
        replace(child)
      }
    }
    for (const child of tree.children) collect(child)
    replace(tree)
  }
}

// Inline elements that a whitespace-only text node may legitimately separate
// (e.g. the spaces in "a *x* *y* b"). br is intentionally absent: a hard
// break plus a following newline would render as a duplicate line break
// under whitespace-pre-wrap.
const PHRASING = new Set([
  'a', 'abbr', 'b', 'bdi', 'bdo', 'cite', 'code', 'data', 'del', 'dfn', 'em', 'i', 'img',
  'ins', 'kbd', 'mark', 'q', 's', 'samp', 'small', 'span', 'strong', 'sub', 'sup', 'time',
  'u', 'var', 'wbr',
])

// rehype plugin: drop the whitespace-only newlines remark-rehype inserts
// between block nodes. Under whitespace-pre-wrap they would otherwise render
// as extra blank lines around lists, blockquotes and after hard breaks.
// Code (pre/code subtrees) is left untouched so blank lines in fenced code
// blocks survive; text nodes that also carry real content are never touched.
function rehypeStripSyntheticNewlines() {
  const isBlockBoundary = (node: RootContent | undefined): boolean =>
    node === undefined || (node.type === 'element' && !PHRASING.has(node.tagName))
  const visit = (parent: HastRoot | Element): void => {
    if (parent.type === 'element' && (parent.tagName === 'pre' || parent.tagName === 'code')) return
    const children = parent.children as RootContent[]
    const kept: RootContent[] = []
    for (let i = 0; i < children.length; i++) {
      const child = children[i]
      if (child.type === 'element') visit(child)
      if (child.type === 'text') {
        const prev = children[i - 1]
        if (prev !== undefined && prev.type === 'element' && prev.tagName === 'br') {
          // a hard break already renders the newline; a leading one would
          // duplicate under whitespace-pre-wrap
          child.value = child.value.replace(/^[ \t]*\n/, '')
          if (child.value === '') continue
        } else if (
          /^\s*$/.test(child.value) &&
          isBlockBoundary(prev) &&
          isBlockBoundary(children[i + 1])
        ) {
          continue
        }
      }
      kept.push(child)
    }
    parent.children = kept as typeof parent.children
  }
  return (tree: HastRoot): void => {
    visit(tree)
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
  ul: ({ node: _node, children, ...props }) => (
    <ul className="my-1 ml-5 list-disc space-y-1" {...props}>{children}</ul>
  ),
  // keep `start` so a list that begins at "3." is not renumbered from 1
  ol: ({ node: _node, children, ...props }) => (
    <ol className="my-1 ml-5 list-decimal space-y-1" {...props}>{children}</ol>
  ),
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

const remarkPlugins = [remarkUnusedDefinitionsAsText]
const rehypePlugins = [rehypeStripSyntheticNewlines]

export default function OpsPostMarkdown({ text }: { text: string }) {
  return (
    <div className="ops-post-markdown max-w-none space-y-2 whitespace-pre-wrap break-words [&_a]:text-accent [&_a]:underline [&_code]:rounded [&_code]:bg-surface [&_code]:px-1 [&_h1]:text-base [&_h1]:font-semibold [&_h2]:text-base [&_h2]:font-semibold [&_h3]:font-semibold [&_h4]:font-semibold [&_p]:my-1 [&_pre]:overflow-x-auto [&_pre]:whitespace-pre [&_pre]:rounded [&_pre]:bg-surface [&_pre]:p-2 [&_pre]:text-xs [&_pre>code]:bg-transparent [&_pre>code]:p-0">
      <ReactMarkdown
        remarkPlugins={remarkPlugins}
        rehypePlugins={rehypePlugins}
        components={components}
        urlTransform={(url) => safeUrl(url)}
      >
        {text}
      </ReactMarkdown>
    </div>
  )
}
