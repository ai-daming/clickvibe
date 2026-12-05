import { code } from '@streamdown/code'
import { createMermaidPlugin, type MermaidConfig } from '@streamdown/mermaid'
import { memo, useMemo } from 'react'
import { defaultRehypePlugins, Streamdown, type UrlTransform } from 'streamdown'
import { type ResolvedTheme } from '@/theme/theme'
import { useTheme } from '@/theme/theme-control'

const diagramConfig: MermaidConfig = {
  securityLevel: 'strict',
  startOnLoad: false,
  htmlLabels: false,
  maxTextSize: 30_000,
  maxEdges: 250,
  suppressErrorRendering: true,
  dompurifyConfig: { FORBID_TAGS: ['foreignObject', 'image', 'img', 'iframe'] },
  secure: [
    'secure',
    'securityLevel',
    'startOnLoad',
    'maxTextSize',
    'maxEdges',
    'suppressErrorRendering',
    'dompurifyConfig',
    'htmlLabels',
    'themeCSS',
  ],
}

/**
 * Mermaid renders to baked SVG colors, so the diagram theme must follow the
 * resolved console theme (Streamdown's Shiki themes switch through the
 * Tailwind `dark:` variant instead, which keys off html[data-theme]).
 */
function createPlugins(resolved: ResolvedTheme) {
  const diagram = createMermaidPlugin({
    config: { ...diagramConfig, theme: resolved === 'dark' ? 'dark' : 'default' },
  })
  const mermaid = {
    ...diagram,
    getMermaid(config?: MermaidConfig) {
      const renderer = diagram.getMermaid(config)
      return {
        ...renderer,
        async render(id: string, chart: string) {
          // Mermaid may fetch an image while building a diagram, before SVG sanitization.
          // Block node metadata, configuration overrides and CSS resource references.
          if (
            /^\s*---(?:\r?\n|$)|%%\s*\{|@\s*\{|@import|(?:url|image-set)\s*\(|(?:classDef|style|linkStyle)[^\r\n]*\\/i.test(
              chart,
            )
          ) {
            throw new Error('This diagram contains unsupported configuration, node metadata or resources.')
          }
          return renderer.render(id, chart)
        },
      }
    },
  }
  return { code, mermaid }
}

const rehypePlugins = [defaultRehypePlugins.sanitize!, defaultRehypePlugins.harden!]
const urlTransform: UrlTransform = (url, key) => {
  if (key !== 'href') return undefined
  return /^(https?:\/\/|mailto:|#)/i.test(url) ? url : undefined
}

export const RunMarkdown = memo(function RunMarkdown({ children }: { children: string }) {
  const { resolved } = useTheme()
  const plugins = useMemo(() => createPlugins(resolved), [resolved])
  return (
    // The key remounts rendered blocks when the theme flips so existing
    // Mermaid diagrams re-render with the new palette.
    <Streamdown
      key={resolved}
      className="min-w-0 wrap-anywhere"
      mode="static"
      plugins={plugins}
      rehypePlugins={rehypePlugins}
      mermaid={{
        errorComponent: ({ chart }) => (
          <div>
            <p className="text-muted-foreground">Unable to render this Mermaid diagram.</p>
            <pre className="whitespace-pre-wrap wrap-anywhere">{chart}</pre>
          </div>
        ),
      }}
      skipHtml
      disallowedElements={['img']}
      urlTransform={urlTransform}
      codeBlockMaxHeight={0}
      tableMaxHeight={0}
    >
      {children}
    </Streamdown>
  )
})
