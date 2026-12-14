"use client"

import * as React from "react"
import { useLocale } from "next-intl"
import { ChevronDown, Workflow, Check } from "lucide-react"

const stages = [
  ["researcher", "调研", "Research", "RESEARCHING", ["antigravity", "codex", "claude"]],
  ["architect", "架构", "Design", "ARCHITECTING", ["claude", "codex"]],
  ["developer", "开发", "Build", "DEVELOPING", ["codex"]],
  ["reviewer", "审查", "Review", "REVIEWING", ["codex"]],
  ["acceptor", "验收", "Accept", "ACCEPTING", ["antigravity"]],
] as const
const names: Record<string, string> = { antigravity: "Antigravity", codex: "Codex", claude: "Claude" }
export type Plan = {
  providers: Record<string, string>
  instructions: Record<string, string>
  budget: number
  simulation: boolean
}
export function defaultPlan(): Plan {
  return { providers: Object.fromEntries(stages.map(([key,,,, choices]) => [key, choices[0]])), instructions: {}, budget: 10, simulation: false }
}
export function isPlatform(type?: string) {
  return stages.some(([key]) => type === "ap-" + key)
}
export function TeamEditor({ plan, change, owner }: { plan: Plan, change: (value: Plan) => void, owner: string }) {
  const cn = useLocale().startsWith("zh")
  const label = (zh: string, en: string) => cn ? zh : en
  const [title, setTitle] = React.useState("")
  const [saved, setSaved] = React.useState<Record<string, Plan>>({})
  const [feedback, setFeedback] = React.useState("")
  const key = "runweft.teams.v1." + owner
  React.useEffect(() => {
    try { setSaved(JSON.parse(localStorage.getItem(key) || "{}")) } catch { setSaved({}) }
  }, [key])
  function persist(remove: boolean) {
    const next = { ...saved }
    if (remove) delete next[title.trim()]
    else next[title.trim()] = plan
    try {
      localStorage.setItem(key, JSON.stringify(next))
      setSaved(next)
      setFeedback(remove ? label("已删除", "Removed") : label("已保存到本机", "Saved locally"))
    } catch { setFeedback(label("本机存储不可用", "Local storage unavailable")) }
  }
  const input = "min-w-0 rounded-md border bg-background px-2 py-1 text-xs outline-none focus:ring-2 focus:ring-ring"
  return <details className="group/team mb-3 rounded-xl border bg-muted/30 text-xs">
    <summary className="flex cursor-pointer list-none items-center gap-2 p-3">
      <Workflow className="size-4 shrink-0" />
      <strong>{label("编排团队", "Configure team")}</strong>
      <span className="truncate text-muted-foreground">{plan.simulation ? label("模拟演练", "Simulation") : stages.map(([k]) => names[plan.providers[k] ?? ""]).join(" → ")}</span>
      <ChevronDown className="ml-auto size-4 shrink-0 group-open/team:rotate-180" />
    </summary>
    <div className="max-h-[42vh] space-y-3 overflow-y-auto border-t p-3">
      <div className="flex flex-wrap items-center gap-2">
        <select className={input} aria-label={label("套用方案","Load team")} value="" onChange={e => {
          const id = e.currentTarget.value
          if (!id) return
          setTitle(id === "reset" ? "" : id.slice(1))
          change(id === "reset" ? defaultPlan() : saved[id.slice(1)] ?? defaultPlan())
          setFeedback("")
        }}>
          <option value="">{label("套用方案", "Load team")}</option>
          <option value="reset">{label("默认团队", "Default team")}</option>
          {Object.keys(saved).map(name => <option key={name} value={"@" + name}>{name}</option>)}
        </select>
        <input className={input + " flex-1"} maxLength={48} placeholder={label("方案名", "Team name")} value={title} onChange={e => {setTitle(e.target.value);setFeedback("")}} />
        <button type="button" disabled={!title.trim() || title.trim() === "__proto__"} className="font-medium disabled:opacity-40" onClick={() => persist(false)}>{Object.hasOwn(saved,title.trim()) ? label("更新","Update") : label("保存","Save")}</button>
        {Object.hasOwn(saved,title.trim()) && <button type="button" className="text-muted-foreground" onClick={() => persist(true)}>{label("删除","Delete")}</button>}
        <span role="status">{feedback}</span>
      </div>
      <p className="text-muted-foreground">{label("五个角色按顺序协作，开发后自动执行项目检查。审查使用隔离环境，验收需要浏览器。", "Five stages run in order with project checks after development, isolated review and browser acceptance.")}</p>
      {stages.map(([role, zh, en,, choices], i) => <div key={role} className="flex flex-wrap items-center gap-2">
        <label className="flex w-16 items-center gap-2" htmlFor={"ap-" + role}><span className="tabular-nums text-muted-foreground">0{i+1}</span>{label(zh,en)}</label>
        <select id={"ap-" + role} className={input + " w-28"} disabled={choices.length === 1 || plan.simulation} value={plan.providers[role]} onChange={e => change({...plan, providers: {...plan.providers, [role]: e.target.value}})}>
          {choices.map(id => <option key={id} value={id}>{names[id]}</option>)}
        </select>
        <textarea rows={1} className={input + " min-w-32 flex-1 resize-y"} maxLength={3000} aria-label={label(zh+"要求",en+" instructions")} placeholder={label("补充职责与交付要求", "Role instructions")} value={plan.instructions[role] || ""} onChange={e => change({...plan, instructions:{...plan.instructions, [role]:e.target.value}})} />
      </div>)}
      <div className="flex flex-wrap items-center justify-between gap-2">
        <label>{label("Claude 预算（美元）", "Claude budget (USD)")} <input className={input + " w-20"} type="number" min="0.01" max="100" step="0.01" value={plan.budget || ""} onChange={e => change({...plan, budget: Number(e.target.value)})} /></label>
        <label className="flex items-center gap-1"><input type="checkbox" checked={plan.simulation} onChange={e => change({...plan, simulation:e.target.checked})} />{label("模拟演练（不调用模型）", "Simulate without models")}</label>
      </div>
      {!(plan.budget > 0 && plan.budget <= 100) && <p role="alert">{label("预算应大于 0 且不超过 100。","Enter a budget above 0 and up to 100.")}</p>}
      <p className="text-muted-foreground">{plan.simulation ? label("使用固定样例输出。Git 项目仍会运行配置的检查。","Uses fixture outputs. Configured repository checks still run.") : label("选择已提交的 Git 项目。只读取已提交版本，模型调用可能产生费用。","Select a committed Git project. Only committed changes are used. Provider charges may apply.")}</p>
    </div>
  </details>
}

export function StageStatus({stage, reason}: {stage: string, reason: string}) {
  const cn = useLocale().startsWith("zh")
  const active = stages.findIndex(row => row[3] === stage)
  const labels: Record<string, string> = cn
    ? {GATING:"项目检查",AWAITING_HUMAN:"等你补充说明",DONE:"已完成",ABORTED:"已停止"}
    : {GATING:"Project checks",AWAITING_HUMAN:"Input needed",DONE:"Completed",ABORTED:"Stopped"}
  return <div role="status" className="mb-2 flex flex-wrap items-center gap-2 text-xs">
    {stages.map(([key,zh,en],i) => <span key={key} className={i === active ? "rounded-md bg-primary px-2 py-1 text-primary-foreground" : "text-muted-foreground"}>{cn ? zh : en}</span>)}
    {stage === "DONE" && <Check className="size-4" />}
    <strong>{labels[stage]}</strong>
    {stage === "AWAITING_HUMAN" && <span className="break-all text-muted-foreground">{reason}</span>}
  </div>
}
