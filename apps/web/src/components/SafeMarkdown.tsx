import ReactMarkdown from 'react-markdown'

// SafeMarkdown renders assistant replies as Markdown. react-markdown's
// default pipeline skips raw HTML nodes entirely (no rehype-raw), so a
// <script> or <img onerror> in a reply never becomes executable markup.
// No rehype-raw, no allowDangerousUrl — this is the XSS boundary; tests
// pin it.
export default function SafeMarkdown({ text }: { text: string }) {
  return (
    <div className="prose-sm max-w-none space-y-2 break-words [&_a]:text-accent [&_a]:underline [&_code]:rounded [&_code]:bg-surface [&_code]:px-1 [&_h1]:text-base [&_h1]:font-semibold [&_h2]:text-base [&_h2]:font-semibold [&_h3]:font-semibold [&_li]:ml-4 [&_li]:list-disc [&_ol]:list-decimal [&_p]:my-1 [&_pre]:overflow-x-auto [&_pre]:rounded [&_pre]:bg-surface [&_pre]:p-2 [&_pre]:text-xs">
      <ReactMarkdown>{text}</ReactMarkdown>
    </div>
  )
}
