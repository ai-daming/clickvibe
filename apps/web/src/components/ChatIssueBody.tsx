import type { Item } from '../api/types'
import { safeHttpUrl } from '../lib/url'
import { dependencyRefs, waitingRefs } from './ops/overviewModel'
import SafeMarkdown from './SafeMarkdown'

export default function ChatIssueBody({ item, issueUrl }: { item?: Item; issueUrl?: string }) {
  const url = safeHttpUrl(item?.issue.url || issueUrl)
  const waiting = item ? waitingRefs(item) : []
  const refs = item ? [...new Set([...dependencyRefs(item), ...waiting])] : []

  return (
    <>
      {item?.issue.title && <h2 className="break-words font-semibold">{item.issue.title}</h2>}
      {item ? (
        item.issue.body?.trim() ? <SafeMarkdown text={item.issue.body} /> : <p className="text-inkMuted">工单没有正文。</p>
      ) : <p className="text-inkMuted">暂未读取到工单正文。</p>}
      {refs.length > 0 && (
        <section aria-label="依赖工单" className="space-y-1 border-t border-line pt-3">
          <h2 className="font-semibold">依赖工单</h2>
          <ul className="list-inside list-disc space-y-1 break-words">
            {refs.map((ref) => {
              const link = safeHttpUrl(ref)
              return (
                <li key={ref}>
                  {link ? <a href={link} target="_blank" rel="noopener noreferrer" className="text-accent underline">{ref}</a> : ref}
                  {waiting.includes(ref) && <span className="ml-2 text-xs text-inkMuted">等待该依赖</span>}
                </li>
              )
            })}
          </ul>
        </section>
      )}
      {url && <a href={url} target="_blank" rel="noopener noreferrer" className="inline-block text-accent underline">查看 GitHub Issue</a>}
    </>
  )
}
