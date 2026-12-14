import { deliveryRows } from "./session-actions"

const labels = {
  sending: ["正在提交", "Sending"],
  native_queued: ["等待原窗口处理", "Waiting for original window"],
  accepted: ["已接收，等待启动", "Accepted, waiting for start"],
  started: ["已开始执行", "Started"],
  unknown: ["结果未知，请先核对原窗口", "Unconfirmed. Check original window first"],
  failed: ["提交失败", "Submission failed"],
}

export function DeliveryStatus({ queue, chinese }: {
  queue: { items: { clientMessageId: string }[]; deliveries?: unknown } | null
  chinese: boolean
}) {
  const rows = deliveryRows(queue)
  const first = rows[0]
  if (!first) return null
  const index = chinese ? 0 : 1
  const warning = first.status === "unknown" || first.status === "failed"
  return (
    <details className="mx-3 my-1 rounded-lg border bg-muted/30 text-xs">
      <summary className="cursor-pointer px-3 py-2 text-muted-foreground">
        <span className={warning ? "font-medium text-destructive" : "font-medium text-foreground"} aria-live="polite">
          {labels[first.status][index]}
        </span>
        <span className="ml-2">{chinese ? "投递记录" : "Delivery history"} · {rows.length}</span>
      </summary>
      <ul className="max-h-40 space-y-2 overflow-y-auto border-t px-3 py-2">
        {rows.map(row => (
          <li key={row.clientMessageId} className="flex flex-wrap items-center gap-x-2 gap-y-1">
            <time className="text-muted-foreground" dateTime={row.createdAt}>
              {new Date(row.createdAt).toLocaleString(chinese ? "zh-CN" : "en", { month: "numeric", day: "numeric", hour: "2-digit", minute: "2-digit" })}
            </time>
            <span>{labels[row.status][index]}</span>
            <span className="min-w-0 flex-1 truncate text-muted-foreground" title={row.preview}>{row.preview}</span>
            <code title={[row.clientMessageId, row.nativeQueueId, row.turnId].filter(Boolean).join(" / ")} className="text-muted-foreground">
              #{row.clientMessageId.slice(-6)}
            </code>
          </li>
        ))}
      </ul>
    </details>
  )
}
