/** Shared by the web and desktop composers. Status may arrive before capabilities. */
export function sessionActions(input: {
  busy: boolean
  online: boolean
  creating: boolean
  takeover: boolean
  canQueue: boolean
  queued: boolean
  canInterrupt: boolean
}) {
  const writable = input.online && !input.creating && input.takeover
  const queueMode = writable && input.canQueue && (input.busy || input.queued)
  const showBusyControls = writable && input.busy
  return {
    queueMode, showBusyControls,
    showInterrupt: showBusyControls && input.canInterrupt,
    acceptsUserInput: input.online && (!input.busy || queueMode),
  }
}

export function primaryInterrupt(
  interruptible: boolean, queueSubmitReady: boolean, commandVisible: boolean,
) {
  return interruptible && !queueSubmitReady && !commandVisible
}

type Delivery = {
  status: "sending" | "native_queued" | "accepted" | "started" | "unknown" | "failed"
  clientMessageId: string
  preview: string
  createdAt: string
  nativeQueueId?: string
  turnId?: string
}

export function deliveryRows(queue: { items: { clientMessageId: string }[]; deliveries?: unknown } | null): Delivery[] {
  if (!Array.isArray(queue?.deliveries)) return []
  const shown = new Set(queue.items.map(item => item.clientMessageId))
  return queue.deliveries.filter((item): item is Delivery =>
    item && typeof item.clientMessageId === "string" && !shown.has(item.clientMessageId)
    && ["sending", "native_queued", "accepted", "started", "unknown", "failed"].includes(item.status)
    && typeof item.preview === "string" && typeof item.createdAt === "string"
  )
}

// Permissions come from the capability snapshot. Never retarget a stale click
// to a newer turn whose state arrived ahead of its capabilities.
export function codexControls(state: {
  externalSessionId?: string | null
  metadata: Record<string, unknown>
} | null | undefined, metadata: unknown) {
  const raw = (metadata as { control?: Record<string, unknown> } | null)?.control
  const turn = state?.metadata?.turn_id
  const expectedTurnId = typeof turn === "string" ? turn : undefined
  const limited = state?.metadata?.externalTextOnly === true
  if (!raw) return { expectedTurnId, limited, managed: false, canOpenOwner: false, stale: false }
  const stale = raw.threadId !== state?.externalSessionId ||
    (typeof raw.turnId === "string" && raw.turnId !== expectedTurnId)
  return { expectedTurnId, limited: limited || raw.settingsWritable === false || stale,
    managed: raw.owner === "managed", stale,
    canOpenOwner: !stale && Boolean(state?.externalSessionId && expectedTurnId)
      && raw.owner === "external" && raw.turnId === expectedTurnId && raw.interrupt === false }
}
