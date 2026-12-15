"use client"

import * as React from "react"
import {
  Workflow,
  Plus,
  Trash2,
  Play,
  Square,
  CircleCheck,
  ArrowUpRight,
  Loader2,
  Sparkles,
  Save,
  Copy,
} from "lucide-react"
import { Dialog, DialogContent, DialogTitle, DialogDescription, DialogTrigger } from "@/components/ui/dialog"
import { apiClient, apiPath } from "@/lib/api"
import { workflowApi } from "@/features/dashboard/runtime-workflows"
import { findCapability } from "./session/capabilities"
import { dashboardApi } from "@/features/dashboard/api"
import { useTranslations } from "next-intl"
import type { ProtocolModelCatalog, ProtocolPermissionCatalog } from "@/features/dashboard/types"
import {
  catalogItemEnabled,
  modelIdsForSelectionId,
  permissionCatalogI18nText,
  selectionIdForModelCatalog,
} from "./session/catalog-selection"
import { createClientId } from "@/lib/id"

type NodeSpec = {
  id: string
  name: string
  connectorId: string
  projectId: string
  runtimeId: string
  instructions: string
  depends: string[]
  model?: string
  permission?: string
  simulate?: boolean // Legacy drafts require explicit Agent selection before a real run.
}
type Plan = { name: string; parallel: number; nodes: NodeSpec[] }
type Template = { id: string; name: string; plan: Plan }
type Run = {
  version?: string
  id: string
  goal: string
  status: string
  createdAt: string
  plan: Plan
  steps: { nodeId: string; sessionId?: string; status: string; detail: string; output: string }[]
}
type Device = { id: string; name: string; online: boolean }
type Target = { id: string; connectorId: string; name: string }
type Inventory = {
  devices: Device[]
  agents: (Target & { type: string; status: string })[]
  projects: (Target & { cwd: string })[]
}
type Grant = {
  id: string
  devices: string[]
  writable: boolean
  approvals: boolean
  workspace: boolean
  expiresAt: string
}
type Props = {
  owner: string
  serverUrl?: string
  token: string
  connector: string
  runtime: string
  cwd?: string
  initialGoal: string
  openSession: (id: string) => void
}

const emptyScope = { devices: [] as string[], writable: false, approvals: false, workspace: false }
const field =
  "min-w-0 rounded-lg border border-border bg-background px-2.5 py-2 text-sm text-foreground focus-visible:outline-ring"
const secondary =
  "inline-flex shrink-0 items-center justify-center gap-1.5 rounded-lg border px-3 py-2 text-xs font-medium hover:bg-muted disabled:opacity-40"
const primary = secondary + " bg-primary text-primary-foreground hover:bg-primary/90"
const statusLabel: Record<string, string> = {
  pending: "等待依赖",
  dispatching: "正在创建",
  running: "执行中",
  done: "已完成",
  skipped: "已跳过",
  stopping: "正在停止",
  interrupting: "正在停止",
  failed: "未完成",
  unknown: "待核对",
  unconfirmed: "停止未确认",
  stopped: "已停止",
  waiting_approval: "等待审批",
  waiting: "等待输入",
  blocked: "已阻塞",
}
function live(status: string) {
  return ["running", "stopping"].includes(status)
}
type Catalogs = {
  models: ProtocolModelCatalog | null
  permissions: ProtocolPermissionCatalog | null
  hint?: string
  scoped?: boolean
}

// Some ACP programs report their choices only after opening a workspace.
// Never send a prompt, answer a dialog, or reuse this probe for execution.
async function workspaceModels(
  token: string,
  connectorId: string,
  runtimeId: string,
  projectId: string,
): Promise<Catalogs> {
  const empty = { models: null, permissions: null, scoped: true }
  if (!projectId) return { ...empty, hint: "选择项目后同步模型和推理强度。" }
  let op = await workflowApi.prepare(token, {
    connectorId,
    runtimeId,
    projectId,
    clientPreparationId: createClientId("models"),
  })
  try {
    const until = Date.now() + 30000
    let delay = 150
    while (op.state.phase === "opening" && !op.state.interactions?.length && Date.now() < until) {
      await new Promise((resolve) => setTimeout(resolve, delay))
      delay = Math.min(delay * 2, 1000)
      op = await workflowApi.get(token, "preparation", op.id)
    }
    if (op.state.interactions?.length) return { ...empty, hint: "请先在新会话中完成此 Agent 的初始化。" }
    if (op.state.phase !== "ready")
      return { ...empty, hint: op.state.failure?.message || "项目模型同步超时，请重试。" }
    return { ...empty, models: op.state.catalog ?? null }
  } finally {
    if (op.state.canCancel) await workflowApi.cancel(token, op)
  }
}
function createCatalogLoader(token: string) {
  const requests = new Map<string, Promise<Catalogs>>()
  const workspaces = new Map<string, Catalogs>()
  return (device: string, runtime: string, project: string, codex: boolean, force: boolean) => {
    const key = JSON.stringify([device, runtime, project])
    const pending = requests.get(key)
    if (pending) return pending
    const cached = workspaces.get(key)
    if (cached && !force) return Promise.resolve(cached)
    const request = Promise.all([
      dashboardApi
        .getConnectorRuntimeModelCatalog(token, device, runtime)
        .then((r) => r.catalog)
        .catch(() => null),
      codex
        ? dashboardApi
            .getConnectorRuntimePermissionCatalog(token, device, runtime)
            .then((r) => r.catalog)
            .catch(() => null)
        : null,
    ])
      .then(async ([models, permissions]): Promise<Catalogs> => {
        if (codex || models?.models.length) return { models, permissions }
        const { capabilitySet } = await dashboardApi.getConnectorRuntimeCapabilities(token, device, runtime)
        const prepare = findCapability(capabilitySet, "runtime.workspace.prepare", runtime)
        if (!prepare?.supported || !prepare.allowed || !prepare.available) return { models, permissions }
        const result = await workspaceModels(token, device, runtime, project)
        workspaces.set(key, result)
        return result
      })
      .catch(() => ({ models: null, permissions: null, hint: "无法同步模型，请检查设备连接。" }))
      .finally(() => requests.delete(key))
    requests.set(key, request)
    return request
  }
}
function TargetSelect({
  label,
  value,
  items,
  onChange,
}: {
  label: string
  value: string
  items: { id: string; name: string }[]
  onChange: (id: string) => void
}) {
  return (
    <select aria-label={label} value={value} className={field} onChange={(e) => onChange(e.target.value)}>
      {(label !== "设备" || !items.some((v) => v.id === value)) && <option value="">选择{label}</option>}
      {items.map((item) => (
        <option key={item.id} value={item.id}>
          {item.name}
        </option>
      ))}
    </select>
  )
}
function AgentSettings({
  node,
  catalogFor,
  codex,
  change,
}: {
  node: NodeSpec
  catalogFor: ReturnType<typeof createCatalogLoader>
  codex: boolean
  change: (patch: Partial<NodeSpec>) => void
}) {
  const tNew = useTranslations("dashboard.new")
  const [data, setData] = React.useState<Catalogs>()
  const [retry, reload] = React.useReducer((n: number) => n + 1, 0)
  React.useEffect(() => {
    if (!node.connectorId || !node.runtimeId) return
    let active = true,
      pending = false
    let force = retry > 0
    const refresh = async () => {
      if (pending || document.hidden) return
      pending = true
      if (force) setData(undefined)
      const result = await catalogFor(node.connectorId, node.runtimeId, node.projectId, codex, force)
      force = false
      pending = false
      if (active) setData(result)
    }
    void refresh()
    const interval = window.setInterval(refresh, 60000)
    window.addEventListener("focus", refresh)
    return () => {
      active = false
      window.clearInterval(interval)
      window.removeEventListener("focus", refresh)
    }
  }, [node.connectorId, node.runtimeId, node.projectId, codex, catalogFor, retry])
  const catalog = data?.models ?? null
  const permissions = data?.permissions ?? null
  const selected = modelIdsForSelectionId(catalog, node.model, true)
  const models = catalog?.models ?? []
  const defaultModel =
    models.find((m) => m.default && catalogItemEnabled(m)) ??
    models.find((m) => m.id === "default" && catalogItemEnabled(m))
  const model = node.model ? models.find((m) => m.id === selected?.modelId) : defaultModel
  const efforts = model?.reasoningItems ?? []
  const missing = node.model && !selected
  const missingPermission =
    node.permission && !permissions?.permissions.some((p) => p.selectionId === node.permission)
  function choose(id: string) {
    if (!id) {
      change({ model: "" })
      return
    }
    const item = models.find((m) => m.id === id)
    if (!item) return
    // Some providers expose selectable IDs only on efforts and flag no default.
    const options = item.reasoningItems.filter(catalogItemEnabled)
    const recommended = (item.metadata?.raw as { defaultReasoningEffort?: string } | undefined)
      ?.defaultReasoningEffort
    const selection =
      selectionIdForModelCatalog(catalog, id, "") ??
      (options.find((r) => r.id === recommended) ?? options[0])?.selectionId
    if (selection) change({ model: selection })
  }
  const unavailable = data && (!models.length || (codex && !permissions?.permissions.length))
  const defaultLabel = defaultModel ? "默认 · " + (defaultModel.displayName || defaultModel.id) : "默认模型"
  return (
    <>
      <select
        aria-label="模型"
        className={field}
        value={missing ? "missing" : (selected?.modelId ?? "")}
        onChange={(e) => choose(e.target.value)}
      >
        <option value="">{data || !node.runtimeId ? defaultLabel : "加载模型…"}</option>
        {missing && (
          <option disabled value="missing">
            {data ? "已保存模型不可用" : "同步模型…"}
          </option>
        )}
        {models.map((m) => (
          <option
            key={m.id}
            value={m.id}
            disabled={
              !catalogItemEnabled(m) || (!m.selectionId && !m.reasoningItems.some(catalogItemEnabled))
            }
          >
            {m.displayName || m.id}
          </option>
        ))}
      </select>
      <select
        aria-label="推理强度"
        className={field}
        disabled={!efforts.some(catalogItemEnabled) || !model || !catalogItemEnabled(model)}
        value={selected?.reasoningId ?? ""}
        onChange={(e) => {
          if (!model) return
          const selection = selectionIdForModelCatalog(catalog, model.id, e.target.value)
          if (selection) change({ model: selection })
        }}
      >
        {(!efforts.length || !node.model || model?.selectionId) && (
          <option value="">
            {!data
              ? "同步推理强度…"
              : !model
                ? "先选择模型"
                : !efforts.length
                  ? "此模型不支持调节"
                  : "默认推理强度"}
          </option>
        )}
        {efforts.map((r) => (
          <option key={r.id} value={r.id} disabled={!catalogItemEnabled(r)}>
            {r.displayName || r.id}
          </option>
        ))}
      </select>
      {codex && (
        <select
          aria-label="访问权限"
          className={field}
          value={node.permission || ""}
          onChange={(e) => change({ permission: e.target.value })}
        >
          <option value="">{data ? "默认权限" : "加载权限…"}</option>
          {missingPermission && (
            <option disabled value={node.permission}>
              {data ? "已保存权限不可用" : "同步权限…"}
            </option>
          )}
          {permissions?.permissions.map((p) => (
            <option key={p.id} value={p.selectionId} disabled={!catalogItemEnabled(p)}>
              {permissionCatalogI18nText(tNew, permissions, p, "labelKey") || p.id}
            </option>
          ))}
        </select>
      )}
      {data && (data.scoped || unavailable || missing || missingPermission) && (
        <div role="status" className="col-span-full text-xs text-muted-foreground">
          {data.hint ||
            (missing || missingPermission
              ? "已保存的设置在此设备或项目上不可用，请核对后重新选择。"
              : unavailable
                ? catalog && !models.length
                  ? "此 Agent 未提供可选模型。"
                  : "设备未返回完整目录。"
                : "模型和推理强度来自当前项目。")}
          <button type="button" className="ml-2 underline" onClick={reload}>
            重新同步
          </button>
        </div>
      )}
    </>
  )
}
function suggest(run: Run, base: NodeSpec): Plan {
  const text = run.steps[0]?.output || ""
  const nodes = JSON.parse(text.slice(text.indexOf("["), text.lastIndexOf("]") + 1)) as {
    name: string
    instructions: string
    depends: number[]
  }[]
  if (!Array.isArray(nodes) || !nodes.length || nodes.length > 16) throw Error("请检查建议方案")
  return {
    name: "智能拆分",
    parallel: 2,
    nodes: nodes.map((n, index) => {
      if (
        typeof n?.name !== "string" ||
        !n.name.trim() ||
        n.name.length > 64 ||
        typeof n.instructions !== "string" ||
        !Array.isArray(n.depends) ||
        new Set(n.depends).size !== n.depends.length ||
        n.depends.some((i) => !Number.isInteger(i) || i < 1 || i > index)
      )
        throw Error("依赖无效")
      return {
        ...base,
        id: "n" + (index + 1),
        name: n.name,
        instructions: n.instructions,
        depends: n.depends.map((i) => "n" + i),
      }
    }),
  }
}
function agent(inv: Inventory, n: NodeSpec) {
  return inv.agents.find((a) => a.connectorId === n.connectorId && a.id === n.runtimeId)
}
function isAcp(type?: string) {
  return !!type && !["codex", "claude", "dsh"].includes(type)
}
function layers(nodes: NodeSpec[]) {
  const seen = new Set<string>()
  const result: NodeSpec[][] = []
  while (seen.size < nodes.length) {
    const ready = nodes.filter((n) => !seen.has(n.id) && n.depends.every((dep) => seen.has(dep)))
    if (!ready.length) return null
    result.push(ready)
    ready.forEach((n) => seen.add(n.id))
  }
  return result
}
function cleanNode(inv: Inventory, connector: string, runtime: string, cwd?: string): NodeSpec {
  const connectorId = connector || inv.devices.find((d) => d.online)?.id || inv.devices[0]?.id || ""
  const agents = inv.agents.filter((a) => a.connectorId === connectorId)
  const projects = inv.projects.filter((p) => p.connectorId === connectorId)
  return {
    id: createClientId("n"),
    connectorId,
    runtimeId:
      (agents.find((a) => a.id === runtime) || agents.find((a) => a.status === "running") || agents[0])?.id ||
      "",
    projectId:
      (projects.find((p) => p.cwd === cwd) || (!cwd && projects.length === 1 ? projects[0] : undefined))
        ?.id || "",
    name: "新 Agent",
    instructions: "",
    depends: [],
  }
}
const presets = [
  {
    name: "执行与复核",
    roles: [
      ["执行", "完成任务，说明结果与验证过程。"],
      ["复核", "独立复核上一步的交付，指出风险并给出结论。"],
    ],
  },
  {
    name: "研发交付",
    roles: [
      ["调研", "只读检查项目，定位相关文件、现有行为和约束，列出待验证的问题。"],
      ["设计", "根据调研提出最小改动方案，列出目标文件、风险和可验证的验收标准。不要修改文件。"],
      ["开发", "按方案实现目标并运行相关测试。交接改动清单、验收标准、实际测试结果和未解决的问题。"],
      ["审查", "只读核对实际改动和测试，按严重程度列出问题、文件位置与复现方法。保留验收标准供下游核对。"],
      ["验收", "按目标和审查意见逐项验证，不修改源码。说明通过、未通过和无法验证的项目，附上依据。"],
    ],
  },
] as const

function presetPlan(preset: (typeof presets)[number], base: NodeSpec): Plan {
  const { connectorId, projectId, runtimeId, model, permission } = base
  const ids = preset.roles.map(() => createClientId("n"))
  return {
    name: preset.name,
    parallel: 2,
    nodes: preset.roles.map(([name, instructions], i) => ({
      id: ids[i]!,
      connectorId, projectId, runtimeId, model, permission,
      name, instructions,
      depends: i ? [ids[i - 1]!] : [],
    })),
  }
}
function defaultPlan(data: Inventory, props: Props): Plan {
  return presetPlan(presets[0], cleanNode(data, props.connector, props.runtime, props.cwd))
}
type Draft = { plan: Plan; goal: string; activeId: string; tab: string }
function readDraft(key: string): Draft | undefined {
  try {
    const value = JSON.parse(sessionStorage.getItem(key) || "null")
    if (
      Array.isArray(value?.plan?.nodes) &&
      value.plan.nodes.length > 0 &&
      value.plan.nodes.length <= 16 &&
      value.plan.nodes.every((n: NodeSpec) => typeof n?.name === "string" && Array.isArray(n.depends)) &&
      typeof value.goal === "string" &&
      typeof value.activeId === "string"
    )
      return value
  } catch {}
}
export function TeamBoard(props: Props) {
  const { token, openSession } = props
  const key = "runweft.team.v1." + (props.serverUrl || "") + "." + props.owner
  const [open, setOpen] = React.useState(false)
  const [tab, setTab] = React.useState("编排")
  const [inv, setInv] = React.useState<Inventory>({ devices: [], agents: [], projects: [] })
  const [plan, setPlan] = React.useState<Plan>({ name: presets[0].name, parallel: 2, nodes: [] })
  const [goal, setGoal] = React.useState("")

  const [templates, setTemplates] = React.useState<Template[]>([])
  const [runs, setRuns] = React.useState<Run[]>([])
  const [run, setRun] = React.useState<Run | null>(null)
  const [activeId, select] = React.useState("")
  const [retry, refresh] = React.useReducer((v: number) => v + 1, 0)
  const catalogFor = React.useMemo(() => createCatalogLoader(token), [token, open, retry])
  const [loadError, setLoadError] = React.useState("")
  const [syncError, setSyncError] = React.useState(false)
  const [ready, setReady] = React.useState(false)
  const snapshot = React.useRef<Draft | undefined>(undefined)
  React.useEffect(() => {
    if (plan.nodes.length) snapshot.current = { plan, goal, activeId, tab: tab === "运行" ? "运行" : "编排" }
  }, [plan, goal, activeId, tab])
  React.useEffect(() => {
    // Save only on navigation, resize remount or refresh. Never serialize credentials or grants.
    function save() {
      try {
        if (snapshot.current) sessionStorage.setItem(key, JSON.stringify(snapshot.current))
      } catch {}
    }
    window.addEventListener("pagehide", save)
    return () => {
      window.removeEventListener("pagehide", save)
      save()
    }
  }, [key])
  const [notice, notify] = React.useState("")
  const [busy, working] = React.useState(false)
  const [grants, setGrants] = React.useState<Grant[]>([])
  const [secret, setSecret] = React.useState("")
  const [scope, setScope] = React.useState(emptyScope)
  function clearGrant() {
    setSecret("")
    setScope(emptyScope)
  }
  const last = React.useRef({ requestId: "", body: "" })
  const lock = React.useRef(false)
  const get = React.useCallback(
    <T,>(path: string, signal?: AbortSignal) => apiClient.get<T>("/teams/" + path, { token, signal }),
    [token],
  )
  const post = <T,>(path: string, data: Record<string, unknown>) =>
    apiClient.post<T>("/teams/" + path, data, { token })
  const remove = (path: string) => apiClient.delete("/teams/" + path, { token })
  async function act(fn: () => Promise<void>) {
    if (lock.current) return
    lock.current = true
    working(true)
    notify("")
    try {
      await fn()
    } catch (e) {
      notify(e instanceof Error ? e.message : "操作失败，请重试")
    } finally {
      lock.current = false
      working(false)
    }
  }
  React.useEffect(() => {
    if (!open) return
    const controller = new AbortController()
    const { signal } = controller
    setLoadError("")
    setReady(false)
    void get<Inventory>("inventory", signal)
      .then((data) => {
        if (signal.aborted) return
        setInv(data)
        setPlan((old) => (old.nodes.length ? old : defaultPlan(data, props)))
        setReady(true)
      })
      .catch(() => {
        if (!signal.aborted) setLoadError("无法获取设备和项目")
      })
    return () => controller.abort()
  }, [open, get, retry])
  React.useEffect(() => {
    if (!open) return
    const controller = new AbortController()
    const { signal } = controller
    const loadTab = async () => {
      if (tab === "编排") {
        const list = await get<Template[]>("templates", signal)
        if (!signal.aborted) setTemplates(list)
      } else if (tab === "运行") {
        const list = await get<Run[]>("runs?summary=1", signal)
        if (!signal.aborted) {
          setRuns(list)
          select((id) => id || list[0]?.id || "")
        }
      } else {
        const list = await get<Grant[]>("grants", signal)
        if (!signal.aborted) setGrants(list)
      }
    }
    void loadTab().catch(() => {
      if (!signal.aborted) setLoadError("部分数据未加载")
    })
    return () => controller.abort()
  }, [open, tab, get, retry])
  React.useEffect(() => {
    if (!open || tab !== "运行" || !activeId) return
    const controller = new AbortController()
    const { signal } = controller
    let timer: ReturnType<typeof setTimeout>,
      version = ""
    const poll = async () => {
      try {
        const result = await get<Run | undefined>(
          "runs/" + encodeURIComponent(activeId) + (version ? "?after=" + encodeURIComponent(version) : ""),
          signal,
        )
        if (signal.aborted) return
        setSyncError(false)
        if (result) {
          version = result.version || ""
          setRun((old) =>
            old?.id === result.id && old.status === "stopping" && result.status === "running" ? old : result,
          )
          if (!live(result.status)) return
        }
        timer = setTimeout(poll, version ? 0 : 1800)
      } catch {
        if (signal.aborted) return
        setSyncError(true)
        timer = setTimeout(poll, 1800)
      }
    }
    void poll()
    return () => {
      controller.abort()
      clearTimeout(timer)
    }
  }, [open, get, tab, activeId, retry])
  function change(id: string, patch: Partial<NodeSpec>) {
    const first = plan.nodes[0]!
    const fillProject = id === first.id && !first.projectId && patch.projectId && !patch.connectorId
    setPlan({
      ...plan,
      nodes: plan.nodes.map((n) => {
        if (n.id === id) {
          const next = { ...n, ...patch }
          if (patch.runtimeId !== undefined) delete next.simulate
          return next
        }
        if (fillProject && !n.projectId && n.connectorId === first.connectorId)
          return { ...n, projectId: patch.projectId! }
        return n
      }),
    })
  }
  function add(n: NodeSpec) {
    setPlan({ ...plan, nodes: [...plan.nodes, { ...n, id: createClientId("n"), depends: [] }] })
  }
  function load(p: Plan) {
    setPlan(p)
    setTab("编排")
    notify("")
  }
  function start(planner = false) {
    void act(async () => {
      let body = { plan, goal }
      if (planner) {
        const base = plan.nodes[0]!
        body = {
          plan: {
            name: "拆解任务",
            parallel: 1,
            nodes: [
              {
                ...base,
                name: "规划师",
                depends: [],
                instructions:
                  "仅做任务规划，不执行任务，不修改文件。将目标拆成 2 到 6 个角色，建议并行和汇总步骤。仅输出 JSON 数组，每项包含 name、instructions 与 depends。depends 是从 1 开始的前置步骤编号数组，仅引用排在本步骤之前的步骤，无依赖填 []。",
              },
            ],
          },
          goal,
        }
      }
      const key = JSON.stringify(body)
      if (last.current.body !== key) last.current = { body: key, requestId: createClientId("run") }
      const result = await post<Run>("runs", { ...body, requestId: last.current.requestId })
      last.current.body = ""
      setRuns((old) => [result, ...old.filter((r) => r.id !== result.id)])
      setRun(result)
      select(result.id)
      setTab("运行")
    })
  }
  const workers = run && !live(run.status) ? run.steps.flatMap((step) => {
    const node = run.plan.nodes.find((n) => n.id === step.nodeId)
    return step.sessionId && node && isAcp(agent(inv, node)?.type) &&
      ["done", "failed", "stopped"].includes(step.status) ? [step.sessionId] : []
  }) : []
  function releaseWorkers() {
    if (!confirm("释放本次任务的空闲 ACP 进程？会话记录会保留，不支持恢复的 Agent 将无法继续对话。")) return
    void act(async () => {
      let closed = 0
      let failed = 0
      for (const id of workers) {
        try {
          const { state } = await dashboardApi.getSessionRuntimeState(token, id)
          const ownerGeneration = state.metadata.ownerGeneration
          if (state.status !== "idle" || typeof ownerGeneration !== "string") continue
          const result = await workflowApi.close(token, id, {
            ownerGeneration,
            closeOperationId: createClientId("close"),
          })
          if (result.closed) closed++
          else failed++
        } catch {
          failed++
        }
      }
      notify(`已释放 ${closed} 个空闲进程` + (failed ? `，${failed} 个未确认，请检查子会话。` : "。"))
    })
  }
  const graph = React.useMemo(() => layers(plan.nodes), [plan.nodes])
  const invalidTarget = plan.nodes.findIndex(
    (n) =>
      n.simulate || !agent(inv, n) || !inv.projects.some((p) => p.connectorId === n.connectorId && p.id === n.projectId),
  )
  const valid =
    ready &&
    graph !== null &&
    plan.nodes.length > 0 &&
    invalidTarget < 0 &&
    plan.nodes.every((n) => n.name.trim())
  const saved = templates.find((x) => x.name === plan.name)
  return (
    <Dialog
      open={open}
      onOpenChange={(v) => {
        if (v && !plan.nodes.length) {
          const draft = readDraft(key)
          if (draft) {
            setPlan(draft.plan)
            select(draft.activeId)
            setTab(draft.tab === "运行" ? "运行" : "编排")
          }
          setGoal(draft?.goal ?? props.initialGoal)
        }
        setOpen(v)
        notify("")
        if (!v) clearGrant()
      }}
    >
      <div className="mb-3 flex justify-center">
        <DialogTrigger asChild>
          <button type="button" className={secondary + " rounded-full bg-card"}>
            <Workflow size={15} />
            多智能体编排
          </button>
        </DialogTrigger>
      </div>
      <DialogContent className="flex max-h-[92dvh] flex-col gap-3 overflow-hidden p-4 sm:max-w-3xl sm:p-6">
        <DialogTitle className="flex items-center gap-2">
          <Workflow size={18} />
          多智能体编排
        </DialogTitle>
        <DialogDescription className="sr-only">跨设备组合 Agent 并在服务端执行团队任务</DialogDescription>
        <div className="flex gap-4 border-b text-sm">
          {["编排", "运行", "MCP 授权"].map((t) => (
            <button
              type="button"
              key={t}
              disabled={busy}
              aria-pressed={tab === t}
              onClick={() => {
                setTab(t)
                notify("")
                clearGrant()
              }}
              className={
                "border-b-2 px-1 pb-2 " +
                (tab === t ? "border-foreground font-semibold" : "border-transparent text-muted-foreground")
              }
            >
              {t}
            </button>
          ))}
        </div>
        {(loadError || (syncError && tab === "运行")) && (
          <div role="alert" className="flex items-center justify-between gap-2 text-xs text-destructive">
            {loadError || "状态同步中断，正在重试"}
            <button className={secondary} onClick={refresh}>
              重新加载
            </button>
          </div>
        )}
        {notice && (
          <p role="status" className="break-words rounded-lg bg-muted p-2 text-xs">
            {notice}
          </p>
        )}
        <div key={tab} className="min-h-0 space-y-3 overflow-y-auto overscroll-contain pr-1">
          {!ready && !loadError && (
            <p role="status" className="text-xs text-muted-foreground">
              正在加载设备和项目…
            </p>
          )}
          {tab === "编排" && ready && (
            <>
              <div className="flex flex-wrap items-center gap-2">
                <input
                  className={field + " w-full sm:w-auto sm:flex-1"}
                  aria-label="方案名"
                  value={plan.name}
                  maxLength={64}
                  onChange={(e) => setPlan({ ...plan, name: e.target.value })}
                />
                <select
                  className={field + " max-w-36"}
                  value=""
                  aria-label="载入方案"
                  onChange={(e) => {
                    const preset = presets.find((p) => "preset:" + p.name === e.target.value)
                    if (preset) {
                      load(presetPlan(preset, plan.nodes[0]!))
                      notify("已沿用首个角色的设备、项目、Agent 和模型设置。请核对各角色权限后再启动。")
                      return
                    }
                    const found = templates.find((t) => t.id === e.target.value)
                    if (found) load(found.plan)
                  }}
                >
                  <option value="">载入方案</option>
                  <optgroup label="内置方案 · 沿用首个角色的设置">
                    {presets.map((p) => (
                      <option key={p.name} value={"preset:" + p.name}>
                        {p.name} · {p.roles.length} 个角色
                      </option>
                    ))}
                  </optgroup>
                  {templates.length > 0 && (
                    <optgroup label="我的方案">
                      {templates.map((t) => (
                        <option key={t.id} value={t.id}>
                          {t.name}
                        </option>
                      ))}
                    </optgroup>
                  )}
                </select>
                <button
                  className={secondary}
                  disabled={busy || !valid || !plan.name.trim()}
                  onClick={() =>
                    act(async () => {
                      await post("templates", plan)
                      setTemplates(await get("templates"))
                      notify("方案已保存到账号")
                    })
                  }
                >
                  <Save size={14} />
                  {saved ? "更新" : "保存"}
                </button>
                {saved && (
                  <button
                    className={secondary}
                    aria-label="删除方案"
                    onClick={() =>
                      act(async () => {
                        if (confirm("删除已保存的方案“" + saved.name + "”？")) {
                          await remove("templates/" + saved.id)
                          setTemplates(await get("templates"))
                        }
                      })
                    }
                  >
                    <Trash2 size={14} />
                  </button>
                )}
              </div>
              <textarea
                aria-label="团队目标"
                className={field + " w-full resize-y"}
                rows={2}
                maxLength={6000}
                placeholder="团队需要完成什么？"
                value={goal}
                onChange={(e) => setGoal(e.target.value)}
              />
              <div className="flex flex-wrap items-center gap-2 text-xs">
                <label>
                  并行上限{" "}
                  <select
                    className={field}
                    value={plan.parallel}
                    onChange={(e) => setPlan({ ...plan, parallel: Number(e.target.value) })}
                  >
                    {[1, 2, 3, 4, 5, 6].map((n) => (
                      <option key={n}>{n}</option>
                    ))}
                  </select>
                </label>
                <button
                  className={secondary}
                  disabled={busy || !goal.trim() || invalidTarget === 0 || !plan.nodes.length}
                  onClick={() => start(true)}
                >
                  <Sparkles size={14} />
                  让首个 Agent 拆解目标
                </button>
                <span className="text-muted-foreground">
                  拆解会调用模型，确认建议后再运行
                </span>
              </div>
              {graph ? (
                <div className="flex flex-wrap items-center gap-1.5 text-xs" aria-label="依赖关系">
                  {graph.map((layer, i) => (
                    <React.Fragment key={i}>
                      {i > 0 && <span className="text-muted-foreground">→</span>}
                      <div className="flex flex-col gap-1">
                        {layer.map((n) => (
                          <span className="max-w-36 truncate rounded-md bg-muted px-2 py-1" key={n.id}>
                            {n.name}
                          </span>
                        ))}
                      </div>
                    </React.Fragment>
                  ))}
                </div>
              ) : (
                <p className="text-destructive" role="alert">
                  依赖中存在循环，请取消其中一条连线。
                </p>
              )}
              {plan.nodes.map((n, i) => {
                const current = agent(inv, n)
                return (
                  <section key={n.id} className="space-y-2 rounded-xl border bg-muted/20 p-3">
                    <div className="flex items-center gap-2">
                      <span className="flex size-6 shrink-0 items-center justify-center rounded-full bg-foreground text-xs text-background">
                        {i + 1}
                      </span>
                      <input
                        aria-label={"角色 " + (i + 1)}
                        className={field + " flex-1 font-medium"}
                        value={n.name}
                        maxLength={64}
                        onChange={(e) => change(n.id, { name: e.target.value })}
                      />
                      <button
                        className={secondary}
                        disabled={plan.nodes.length === 16}
                        title="复制节点"
                        onClick={() => add(n)}
                      >
                        <Copy size={14} />
                      </button>
                      <button
                        className={secondary}
                        aria-label="删除节点"
                        disabled={plan.nodes.length === 1}
                        onClick={() =>
                          setPlan({
                            ...plan,
                            nodes: plan.nodes
                              .filter((item) => item !== n)
                              .map((v) => ({ ...v, depends: v.depends.filter((d) => d !== n.id) })),
                          })
                        }
                      >
                        <Trash2 size={14} />
                      </button>
                    </div>
                    <div className="grid grid-cols-2 gap-2 sm:grid-cols-3">
                      <TargetSelect
                        label="设备"
                        value={n.connectorId}
                        items={inv.devices.map((d) => ({
                          id: d.id,
                          name: (d.online ? "" : "离线 · ") + d.name,
                        }))}
                        onChange={(id) => {
                          const { connectorId, runtimeId, projectId } = cleanNode(inv, id, "")
                          change(n.id, {
                            connectorId,
                            runtimeId,
                            projectId,
                            model: "",
                            permission: "",
                          })
                        }}
                      />
                      <TargetSelect
                        label="项目"
                        value={n.projectId}
                        items={inv.projects
                          .filter((p) => p.connectorId === n.connectorId)
                          .map((p) => ({ id: p.id, name: p.name + " · " + p.cwd }))}
                        onChange={(projectId) =>
                          change(n.id, {
                            projectId,
                            ...(isAcp(current?.type) &&
                            projectId !== n.projectId
                              ? { model: "" }
                              : {}),
                          })
                        }
                      />
                      <TargetSelect
                        label="Agent 实例"
                        value={n.runtimeId}
                        items={inv.agents
                          .filter((a) => a.connectorId === n.connectorId)
                          .map((a) => ({
                            id: a.id,
                            name: (a.name || a.type) + (a.status !== "running" ? " · " + a.status : ""),
                          }))}
                        onChange={(runtimeId) =>
                          change(n.id, { runtimeId, model: "", permission: "" })
                        }
                      />
                      <AgentSettings
                        key={JSON.stringify([n.connectorId, n.runtimeId, n.projectId])}
                        catalogFor={catalogFor}
                        node={n}
                        codex={current?.type === "codex"}
                        change={(patch) => change(n.id, patch)}
                      />
                    </div>
                    <textarea
                      className={field + " w-full resize-y"}
                      aria-label={"职责 " + (i + 1)}
                      placeholder="职责、约束与预期输出"
                      value={n.instructions}
                      maxLength={3000}
                      rows={2}
                      onChange={(e) => change(n.id, { instructions: e.target.value })}
                    />
                    <div className="flex flex-wrap items-center gap-2 text-xs">
                      <span className="text-muted-foreground">
                        {n.depends.length ? "等待完成并接收输出" : "独立执行"}
                      </span>
                      {plan.nodes
                        .filter((v) => v !== n)
                        .map((v) => (
                          <label
                            key={v.id}
                            className="inline-flex max-w-36 items-center gap-1.5 rounded-md border bg-background px-2 py-1"
                          >
                            <input
                              type="checkbox"
                              checked={n.depends.includes(v.id)}
                              onChange={(e) =>
                                change(n.id, {
                                  depends: e.target.checked
                                    ? [...n.depends, v.id]
                                    : n.depends.filter((id) => id !== v.id),
                                })
                              }
                            />
                            <span className="truncate">{v.name}</span>
                          </label>
                        ))}
                      <button
                        className="ml-auto text-muted-foreground hover:underline"
                        disabled={busy || !n.name.trim() || !current || !n.projectId}
                        onClick={() =>
                          act(async () => {
                            const name = "Agent · " + n.name
                            if (templates.some((t) => t.name === name) && !confirm("更新同名 Agent？")) return
                            await post("templates", { name, parallel: 1, nodes: [{ ...n, depends: [] }] })
                            setTemplates(await get("templates"))
                            notify("已保存，可以从下方添加此 Agent")
                          })
                        }
                      >
                        保存为 Agent
                      </button>
                    </div>
                  </section>
                )
              })}
              <div className="flex flex-wrap gap-2">
                <button
                  className={secondary}
                  disabled={plan.nodes.length === 16}
                  onClick={() => add(cleanNode(inv, props.connector, props.runtime, props.cwd))}
                >
                  <Plus size={15} />
                  添加 Agent
                </button>
                <button
                  className={secondary + " ml-auto"}
                  onClick={() => {
                    if (!confirm("清空当前草稿？已保存的方案和运行记录会保留。")) return
                    setPlan(defaultPlan(inv, props))
                    setGoal("")
                    notify("")
                    try {
                      sessionStorage.removeItem(key)
                    } catch {}
                  }}
                >
                  清空草稿
                </button>
                {templates
                  .filter((t) => t.plan.nodes.length === 1)
                  .map((t) => (
                    <button
                      key={t.id}
                      disabled={plan.nodes.length === 16}
                      className={secondary}
                      onClick={() => add(t.plan.nodes[0]!)}
                    >
                      ＋ {t.plan.nodes[0]?.name}
                    </button>
                  ))}
              </div>
            </>
          )}

          {tab === "运行" && (
            <>
              <select
                className={field + " w-full"}
                aria-label="运行记录"
                value={activeId}
                onChange={(e) => select(e.target.value)}
              >
                {!runs.length && <option>暂无任务</option>}
                {runs.map((r) => (
                  <option key={r.id} value={r.id}>
                    {new Date(r.createdAt).toLocaleString()} · {r.plan.name} · {r.goal.slice(0, 35)}
                  </option>
                ))}
              </select>
              {run && run.id === activeId && (
                <>
                  <div className="flex flex-wrap items-center gap-2 text-sm" aria-live="polite">
                    <strong>{statusLabel[run.status]}</strong>
                    <span className="text-muted-foreground">
                      {run.steps.filter((s) => s.status === "done").length} / {run.steps.length}
                    </span>
                    <button
                      className={secondary + " ml-auto"}
                      onClick={() => {
                        setGoal(run.goal)
                        load(run.plan)
                      }}
                    >
                      复用方案
                    </button>
                    {run.status === "running" && (
                      <button
                        className={secondary + " text-destructive"}
                        disabled={busy}
                        onClick={() =>
                          act(async () => {
                            const stopped = await post<Run>("runs/" + run.id + "/stop", {})
                            setRun((old) => (old?.id === stopped.id && live(old.status) ? stopped : old))
                          })
                        }
                      >
                        <Square size={12} fill="currentColor" />
                        停止团队
                      </button>
                    )}
                  </div>
                  <p className="whitespace-pre-wrap break-words text-sm">{run.goal}</p>
                  {run.plan.name === "拆解任务" && run.status === "done" && (
                    <button
                      className={primary}
                      onClick={() => {
                        try {
                          const result = suggest(run, run.plan.nodes[0]!)
                          setGoal(run.goal)
                          load(result)
                          notify("建议已载入，请检查职责、依赖和设备后再启动。")
                        } catch {
                          notify("建议格式不符合要求，请展开输出查看并手动编排。")
                        }
                      }}
                    >
                      载入建议并编辑
                    </button>
                  )}
                  {run.plan.nodes.map((n) => {
                    const st = run.steps.find((s) => s.nodeId === n.id)
                    if (!st) return null
                    return (
                      <section key={n.id} className="space-y-2 rounded-xl border p-3">
                        <div className="flex flex-wrap items-center gap-2">
                          {st.status === "done" ? (
                            <CircleCheck size={16} className="text-emerald-600" />
                          ) : live(st.status) ? (
                            <Loader2 size={15} className="animate-spin" />
                          ) : null}
                          <strong className="break-all">{n.name}</strong>
                          <span className="text-xs text-muted-foreground">
                            {statusLabel[st.status] || st.status}
                          </span>
                          {st.sessionId && st.status !== "dispatching" && (
                            <button
                              className={secondary + " ml-auto"}
                              onClick={() => {
                                setOpen(false)
                                openSession(st.sessionId!)
                              }}
                            >
                              打开会话
                              <ArrowUpRight size={14} />
                            </button>
                          )}
                        </div>
                        <p className="text-xs text-muted-foreground">
                          {inv.devices.find((d) => d.id === n.connectorId)?.name} ·{" "}
                          {agent(inv, n)?.name || n.runtimeId} ·{" "}
                          {inv.projects.find((p) => p.id === n.projectId)?.name}
                        </p>
                        {st.detail && <p className="break-words text-xs">{st.detail}</p>}
                        {st.output && (
                          <details open={run.steps.length === 1}>
                            <summary className="cursor-pointer text-xs">查看输出</summary>
                            <p className="mt-2 whitespace-pre-wrap break-words text-sm">{st.output}</p>
                          </details>
                        )}
                      </section>
                    )
                  })}
                  {workers.length > 0 && (
                    <button className="text-xs text-muted-foreground hover:underline" disabled={busy} onClick={releaseWorkers}>
                      释放空闲 ACP 进程
                    </button>
                  )}
                </>
              )}
            </>
          )}
          {tab === "MCP 授权" && (
            <>
              <p className="text-sm">
                为外部编排工具选择设备。默认可读取所选设备的项目和会话。令牌 30 天后过期，可随时撤销。
              </p>
              <label className="block space-y-1 text-xs text-muted-foreground">
                <span>Streamable HTTP · Bearer 令牌</span>
                <input
                  className={field + " w-full"}
                  aria-label="MCP 服务地址"
                  readOnly
                  value={(props.serverUrl || window.location.origin).replace(/\/$/, "") + apiPath("/mcp")}
                  onFocus={(e) => e.target.select()}
                />
              </label>
              {inv.devices.map((d) => (
                <label key={d.id} className="flex items-center gap-2">
                  <input
                    type="checkbox"
                    checked={scope.devices.includes(d.id)}
                    onChange={(e) =>
                      setScope({
                        ...scope,
                        devices: e.target.checked
                          ? [...scope.devices, d.id]
                          : scope.devices.filter((v) => v !== d.id),
                      })
                    }
                  />
                  {d.name}
                </label>
              ))}
              <div className="space-y-2 border-t pt-3">
                {(["writable", "approvals", "workspace"] as const).map((key, i) => (
                  <label key={key} className="flex items-center gap-2 text-sm">
                    <input
                      type="checkbox"
                      checked={scope[key]}
                      onChange={(e) => setScope({ ...scope, [key]: e.target.checked })}
                    />
                    {
                      [
                        "创建、发送和停止会话及团队任务（可能产生模型费用）",
                        "代为回答审批",
                        "允许读写设备文件和执行终端命令（高权限）",
                      ][i]
                    }
                  </label>
                ))}
              </div>
              <button
                className={primary}
                disabled={busy || !ready || !scope.devices.length}
                onClick={() =>
                  act(async () => {
                    const result = await post<{ token: string; grant: Grant }>("grants", scope)
                    setSecret(result.token)
                    setGrants([result.grant, ...grants])
                  })
                }
              >
                生成令牌
              </button>
              {secret && (
                <div className="space-y-1">
                  <p className="text-xs">仅显示一次，请妥善保管</p>
                  <input
                    aria-label="新令牌"
                    readOnly
                    className={field + " w-full"}
                    value={secret}
                    onFocus={(e) => e.target.select()}
                  />
                </div>
              )}
              {grants.map((g) => (
                <div key={g.id} className="flex items-center justify-between gap-2 border-t pt-2 text-xs">
                  <span>
                    {g.devices.map((id) => inv.devices.find((d) => d.id === id)?.name || id).join("、")} ·
                    读取 {g.writable && "· 执行"} {g.approvals && "· 审批"} {g.workspace && "· 终端"} ·{" "}
                    {new Date(g.expiresAt).toLocaleString()} 到期
                  </span>
                  <button
                    className={secondary}
                    onClick={() =>
                      act(async () => {
                        await remove("grants/" + g.id)
                        setSecret("")
                        setGrants(grants.filter((v) => v.id !== g.id))
                      })
                    }
                  >
                    撤销
                  </button>
                </div>
              ))}
            </>
          )}
        </div>
        {tab === "编排" && (
          <div className="flex items-center justify-between gap-3 border-t pt-3">
            <span className="text-xs text-muted-foreground">
              {!valid
                ? !ready
                  ? "等待设备列表"
                  : !graph
                    ? "请解除循环依赖"
                    : invalidTarget >= 0
                      ? plan.nodes[invalidTarget]?.simulate
                        ? "旧版模拟已停用。请为第 " + (invalidTarget + 1) + " 个角色重新选择 Agent，启动后会真实执行。"
                        : "请为第 " + (invalidTarget + 1) + " 个角色选择可用的 Agent 和项目"
                      : "请填写角色名称"
                : "服务端持续执行。依赖输出会发送至下游设备，模型调用可能产生费用。"}
            </span>
            <button
              className={primary}
              disabled={busy || !valid || !plan.name.trim() || !goal.trim()}
              onClick={() => start()}
            >
              <Play size={14} />
              启动团队
            </button>
          </div>
        )}
      </DialogContent>
    </Dialog>
  )
}
