import assert from "node:assert/strict"
import test from "node:test"
import { primaryInterrupt, sessionActions, deliveryRows, codexControls } from "../integrations/agents-anywhere/session-actions.ts"

test("composer preserves stop, queue and clarification across status and capability changes", () => {
  const stages = ["", "DEVELOPING", "AWAITING_HUMAN", "DONE", "ABORTED"]
  for (const stage of stages) {
    for (let mask = 0; mask < 1024; mask++) {
      const bit = (i: number) => !!(mask & (1 << i))
      const busy = bit(0)
      const input = {
        stage, busy, waitingApproval: busy && bit(1), online: bit(2), creating: bit(3),
        takeover: bit(4), canQueue: bit(5), queued: bit(6), canInterrupt: bit(7),
      }
      const a = sessionActions(input)
      const hasDraft = bit(8)
      const command = bit(9)
      const primary = primaryInterrupt(a.showInterrupt, a.clarifying, a.queueMode && hasDraft, command)
      const secondary = a.showBusyControls && !primary && a.showInterrupt
      const finished = stage === "DONE" || stage === "ABORTED"
      const writable = input.takeover && input.online && !input.creating && !finished
      const context = JSON.stringify({input, hasDraft, command})
      assert.equal(Number(primary) + Number(secondary),
        Number(writable && busy && input.canInterrupt), context)
      if (finished || !input.online) assert.ok(!a.acceptsUserInput, context)
      if (stage || !writable) assert.ok(!a.queueMode, context)
      if (stage === "AWAITING_HUMAN" && input.waitingApproval && writable) {
        assert.ok(a.acceptsUserInput && !primary, context)
      }
      if (writable && !stage && busy && input.canQueue && hasDraft) {
        assert.ok(a.queueMode && a.acceptsUserInput && !primary, context)
      }
    }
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
