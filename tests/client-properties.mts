import assert from "node:assert/strict"
import test from "node:test"
import { primaryInterrupt, sessionActions, deliveryRows, codexControls } from "../integrations/agents-anywhere/session-actions.ts"

test("composer preserves the stop action and queue across capability changes", () => {
  for (let mask = 0; mask < 512; mask++) {
    const bit = (i: number) => !!(mask & (1 << i))
    const input = {
      busy: bit(0), online: bit(1), creating: bit(2), takeover: bit(3),
      canQueue: bit(4), queued: bit(5), canInterrupt: bit(6),
    }
    const a = sessionActions(input)
    const hasDraft = bit(7)
    const command = bit(8)
    const primary = primaryInterrupt(a.showInterrupt, a.queueMode && hasDraft, command)
    const secondary = a.showBusyControls && !primary && a.showInterrupt
    const writable = input.takeover && input.online && !input.creating
    const context = JSON.stringify({input, hasDraft, command})
    assert.equal(Number(primary) + Number(secondary),
      Number(writable && input.busy && input.canInterrupt), context)
    assert.equal(a.queueMode, writable && input.canQueue && (input.busy || input.queued), context)
    assert.equal(a.acceptsUserInput, input.online && (!input.busy || a.queueMode), context)
    if (a.queueMode && hasDraft) assert.ok(!primary, context)
  }
})

test("a stale control snapshot cannot enable actions on another thread or turn", () => {
  for (const threadId of ["original", "other"]) for (const turnId of ["t", "t2"]) {
    const result = codexControls({externalSessionId:"original", metadata:{turn_id:"t"}}, {control:{threadId, turnId}})
    assert.equal(result.expectedTurnId, "t")
    assert.equal(result.stale, threadId !== "original" || turnId !== "t")
    if (result.stale) assert.equal(result.limited, true)
  }
})

test("only a matching external turn without direct interrupt offers navigation", () => {
  const state = { externalSessionId: "original", metadata: { turn_id: "current" } }
  for (const owner of ["external", "managed", "connector", "ipc"])
    for (const threadId of ["original", "other"])
      for (const turnId of ["current", "previous", undefined])
        for (const interrupt of [true, false, undefined]) {
          const { canOpenOwner } = codexControls(state, {control:{ owner, threadId, turnId, interrupt }})
          assert.equal(canOpenOwner, owner === "external" && interrupt === false &&
            threadId === state.externalSessionId && turnId === state.metadata.turn_id)
        }
})

test("a message appears once while a queue handoff is in progress", () => {
  const deliveries = Array.from({length:20}, (_,i) => ({clientMessageId:String(i), preview:"same", createdAt:"now",status:"native_queued"}))
  for(let n=0;n<=deliveries.length;n++){
    const items = deliveries.slice(0,n)
    const rows = deliveryRows({items,deliveries:[...deliveries,null,{}]})
    assert.deepEqual(rows, deliveries.slice(n))
  }
})
