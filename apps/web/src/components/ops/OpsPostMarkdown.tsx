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
//   back as their original source text (verbatim, not rebuilt from parsed
//   fields), including inside blockquotes and list items;
// - ordered lists keep their original start number;
// - links are limited to http:, https: and mailto:, and unsafe links render
//   as plain text with no href at all;
// - images never become <img> elements, so external images never load;
// - the single synthetic newline remark-rehype inserts between block nodes
//   is replaced by the source gap's extra blank lines, so whitespace-pre-wrap
//   keeps the original number of blank lines between paragraphs;
// - malformed Markdown (unclosed fences, stray emphasis/link syntax) is
//   left as readable text by remark's parser instead of throwing.

function normalizeIdentifier(id: string): string {
  return id.trim().toLowerCase().replace(/\s+/g, ' ')
}

// remark plugin: render link definitions that are never referenced back as
// literal text ("[label]: url"), so standalone status lines like
// "[日志]: 完成" remain readable instead of being consumed silently.
function remarkUnusedDefinitionsAsText() {
  return (tree: Root, file?: { value?: unknown }): void => {
    // Exact source slice of a node, so rebuilt text keeps the original
    // characters ("[日志]:   <完成>" stays verbatim, spaces and all).
    const rawSource = (node: Content): string | null => {
      const start = node.position?.start.offset
      const end = node.position?.end.offset
      if (typeof start !== 'number' || typeof end !== 'number') return null
      const source = typeof file?.value === 'string' ? file.value : String(file?.value ?? '')
      return source.slice(start, end)
    }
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
          // Keep the line as written in the source instead of reassembling it
          // from parsed fields; fall back to the field join only when the
          // source slice is unavailable.
          const raw = rawSource(child)
          const text =
            raw ?? `[${child.label ?? child.identifier}]: ${child.url}` + (child.title ? ` "${child.title}"` : '')
          children[i] = {
            type: 'paragraph',
            // Keep the original position so the gap-blank-line plugin can
            // still measure the source around this paragraph.
            position: child.position,
            children: [{ type: 'text', value: text }],
          }
        }
        replace(child)
      }
    }
    for (const child of tree.children) collect(child)
    replace(tree)
  }
}

// rehype plugin: replace the newline remark-rehype synthesizes between block
// nodes (and around loose block containers) with the source gap's extra blank
// lines (newline count in the gap minus the one synthetic newline). Under
// whitespace-pre-wrap this renders exactly the blank lines the post had,
// without duplicating the single break between tightly adjacent blocks (list
// items, hard breaks).
//
// Synthetic newlines are the only newline-only text nodes without a source
// position: real whitespace text (including inside raw inline HTML such as
// "<span> </span>") carries its source position and stays untouched. The
// number of newlines to keep follows the actual render boundary: hast "raw"
// nodes (raw HTML before escaping) render as plain text with no break of
// their own, so a gap touching a raw node keeps the full source newline
// count; a gap between two elements keeps gap minus one because the two
// element boundaries provide one break between them (tight list items with
// a single-LF gap still drop the separator). Code (pre/code subtrees) is
// left untouched so blank lines in fenced code blocks survive.
function rehypeFaithfulGaps() {
  const newlineCount = (value: string): number => (value.match(/\n/g) ?? []).length
  const sourceOf = (file?: { value?: unknown }): string =>
    typeof file?.value === 'string' ? file.value : String(file?.value ?? '')
  let source = ''
  const visit = (parent: HastRoot | Element): void => {
    if (parent.type === 'element' && (parent.tagName === 'pre' || parent.tagName === 'code')) return
    const children = parent.children as RootContent[]
    const kept: RootContent[] = []
    for (let i = 0; i < children.length; i++) {
      const child = children[i]
      if (child.type === 'element') visit(child)
      if (child.type === 'text') {
        const prev = children[i - 1]
        const next = children[i + 1]
        if (prev !== undefined && prev.type === 'element' && prev.tagName === 'br') {
          // a hard break already renders the newline; a leading one would
          // duplicate under whitespace-pre-wrap
          child.value = child.value.replace(/^[ \t]*\n/, '')
          if (child.value === '') continue
        } else if (
          child.position === undefined &&
          /^\s*$/.test(child.value) &&
          child.value.includes('\n')
        ) {
          const prevEnd = prev?.position?.end.offset
          const nextStart = next?.position?.start.offset
          if (typeof prevEnd === 'number' && typeof nextStart === 'number') {
            // Baseline break the two neighbours already provide: an element
            // boundary between two elements renders as one line break, a
            // raw node (escaped to literal text) provides none.
            const baseline =
              prev !== undefined && prev.type === 'element' && next !== undefined && next.type === 'element'
                ? 1
                : 0
            const extra = newlineCount(source.slice(prevEnd, nextStart)) - baseline
            if (extra > 0) {
              child.value = '\n'.repeat(extra)
            } else {
              continue
            }
          } else {
            continue
          }
        }
      }
      kept.push(child)
    }
    parent.children = kept as typeof parent.children
  }
  return (tree: HastRoot, file?: { value?: unknown }): void => {
    source = sourceOf(file)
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
const rehypePlugins = [rehypeFaithfulGaps]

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
