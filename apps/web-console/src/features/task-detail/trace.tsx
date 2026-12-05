// Timeline and disclosure adapted from Vercel AI Elements Chain of Thought.
// https://elements.ai-sdk.dev/api/registry/chain-of-thought
import { Collapsible } from '@base-ui/react/collapsible'
import {
  BrainIcon,
  ChevronDownIcon,
  CircleAlertIcon,
  CircleCheckIcon,
  DotIcon,
  FilePenIcon,
  FileTextIcon,
  MessageSquareIcon,
  TerminalIcon,
  WrenchIcon,
} from 'lucide-react'
import { lazy, type ReactNode, Suspense } from 'react'
import type { LogKind, TraceEntry } from '@/lib/log-normalizer'

export const LazyRunMarkdown = lazy(async () => ({ default: (await import('./run-markdown')).RunMarkdown }))

const icons = {
  message: MessageSquareIcon,
  thinking: BrainIcon,
  file_read: FileTextIcon,
  file_edit: FilePenIcon,
  bash: TerminalIcon,
  tool: WrenchIcon,
  turn: DotIcon,
  result: CircleCheckIcon,
  error: CircleAlertIcon,
  unknown: CircleAlertIcon,
} satisfies Record<LogKind, typeof DotIcon>

function TraceStep({
  kind,
  label,
  metadata,
  preview,
  children,
}: {
  kind: LogKind
  label: string
  metadata: ReactNode
  preview?: string
  children: ReactNode
}) {
  const Icon = icons[kind]
  return (
    <Collapsible.Root className="flex min-w-0 gap-3 py-2" data-trace-kind={kind}>
      <div className="relative mt-1 shrink-0 text-muted-foreground" aria-hidden="true">
        <Icon className="size-4" />
        <div className="absolute inset-y-6 left-1/2 w-px bg-border" />
      </div>
      <div className="min-w-0 flex-1">
        <Collapsible.Trigger className="group flex w-full min-w-0 items-start gap-2 rounded px-1 py-0.5 text-left hover:bg-muted">
          <span className="min-w-0 flex-1">
            <span className="block font-medium wrap-anywhere">{label}</span>
            <span className="block text-xs text-muted-foreground empty:hidden">{metadata}</span>
            {preview && (
              <span className="mt-0.5 line-clamp-2 text-muted-foreground wrap-anywhere group-data-[panel-open]:hidden">
                {preview}
              </span>
            )}
          </span>
          <ChevronDownIcon aria-hidden="true" className="mt-1 size-4 shrink-0 group-data-[panel-open]:rotate-180" />
        </Collapsible.Trigger>
        <Collapsible.Panel className="space-y-2 px-1 py-2">{children}</Collapsible.Panel>
      </div>
    </Collapsible.Root>
  )
}

export function TraceRow({ entry }: { entry: TraceEntry }) {
  const { timestamp, tokensIn, tokensOut, label, kind, text, markdown, raw } = entry
  const metadata = (
    <>
      {timestamp && <time dateTime={timestamp}>{timestamp}</time>}
      {(tokensIn !== undefined || tokensOut !== undefined) && (
        <span>
          {timestamp && ' · '}Tokens in {tokensIn ?? '—'} / out {tokensOut ?? '—'}
        </span>
      )}
    </>
  )
  return (
    <TraceStep kind={kind} label={label} metadata={metadata} {...(text && { preview: text })}>
      {text &&
        (markdown ? (
          <Suspense fallback={<pre className="whitespace-pre-wrap wrap-anywhere">{text}</pre>}>
            <LazyRunMarkdown>{text}</LazyRunMarkdown>
          </Suspense>
        ) : (
          <pre className="whitespace-pre-wrap wrap-anywhere">{text}</pre>
        ))}
      {text ? (
        <details>
          <summary className="cursor-pointer text-xs text-muted-foreground">Raw entry</summary>
          <pre className="mt-1 whitespace-pre-wrap wrap-anywhere">{raw}</pre>
        </details>
      ) : (
        <pre className="whitespace-pre-wrap wrap-anywhere">{raw}</pre>
      )}
    </TraceStep>
  )
}
