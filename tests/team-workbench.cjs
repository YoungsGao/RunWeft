const { chromium } = require(process.env.AA_TEST_PLAYWRIGHT || "playwright-core"),
  assert = require("node:assert/strict")
;(async () => {
  const base = process.env.QA_URL
  const b = await chromium.launch({ executablePath: process.env.AA_TEST_CHROME, headless: true })
  const p = await b.newPage({ locale: "zh-CN", viewport: { width: 1160, height: 840 } })
  try {
    p.setDefaultTimeout(11000)
    await p.route("**/*", (r) =>
      r
        .request()
        .url()
        .startsWith(base + "/")
        ? r.continue()
        : r.abort(),
    )
    p.on("response", (r) => {
      if (r.status() >= 400) console.log(r.status(), new URL(r.url()).pathname.slice(-40))
    })
    p.on("pageerror", (e) => console.log(e.message.slice(0, 120)))
    const res = await p.request.post(base + "/api/v2/auth/login", {
      data: { email: "teams-acp@example.org", password: "long-test-password" },
    })
    assert.equal(res.status(), 200)
    const login = await res.json()
    await p.addInitScript(
      ({ base, login }) => {
        if (location.origin === base) localStorage.setItem("aa.session.v1", JSON.stringify(login))
      },
      { base, login },
    )
    const snap = async (name) => {
      if (process.env.AA_TRACE_DIR)
        await p.screenshot({ path: process.env.AA_TRACE_DIR + "/" + name + ".png" })
    }
    let calls = 0,
      catalogs = 0
    p.on("request", (req) => {
      const url = req.url()
      if (url.includes("/teams/")) calls++
      if (url.includes("/catalogs/model")) catalogs++
    })
    await p.goto(base + "/")
    await p.waitForTimeout(1400)
    const skip = p.getByRole("button", { name: "暂不添加" })
    if (await skip.count()) await skip.first().click()
    const btn = (name) => p.getByRole("button", { name, exact: true }).first()
    await snap("home")
    calls = 0
    catalogs = 0
    const opened = Date.now()
    await btn("多智能体编排").click()
    const d = p.getByRole("dialog").last()
    await d.getByLabel("团队目标").fill("verify user workflow")
    await d.getByLabel("角色 1").fill("调查")
    console.log("METRIC open_ms", Date.now() - opened, "requests", calls, "catalogs", catalogs)
    await snap("editor")
    assert.equal(calls, 2)
    assert.equal(catalogs, 1)
    const opts = await d
      .getByLabel("设备", { exact: true })
      .first()
      .locator("option")
      .evaluateAll((items) => items.map((i) => i.value))
    assert.equal(opts.length, 2)
    await d.getByLabel("设备", { exact: true }).first().selectOption(opts[0])
    await d.getByLabel("设备", { exact: true }).last().selectOption(opts[1])
    for (const [i, name] of ["one", "two"].entries()) {
      const sel = d.getByLabel("项目", { exact: true }).nth(i)
      const id = await sel
        .locator("option")
        .evaluateAll(
          (items, name) => items.find((item) => item.textContent.startsWith(name + " · ")).value,
          name,
        )
      await sel.selectOption(id)
    }
    const model = d.getByLabel("模型", { exact: true }).first()
    const effort = d.getByLabel("推理强度", { exact: true }).first()
    await model.selectOption("deep")
    await effort.selectOption("high")
    await snap("acp-settings")
    await d.getByRole("button", { name: "保存", exact: true }).click()
    await d.getByText("方案已保存到账号").waitFor()
    await d.getByRole("button", { name: "保存为 Agent" }).first().click()
    await d.getByText(/已保存，可以/).waitFor()
    const started = Date.now()
    await d.getByRole("button", { name: "启动团队" }).click()
    await d.getByText("2 / 2").waitFor({ timeout: 20000 })
    console.log("METRIC team_ms", Date.now() - started)
    await snap("result")
    await d.locator("summary").last().click()
    await d.getByText("merged-proof").waitFor()
    console.log("PASS ACP workspace model and effort sent to agent")
    await btn("编排").click()
    const preset = d.getByLabel("载入方案")
    const project = await d.getByLabel("项目", { exact: true }).first().inputValue()
    const posts = []
    p.on("request", (req) => {
      if (req.method() === "POST" && req.url().endsWith("/teams/runs")) posts.push(req.postDataJSON())
    })
    await preset.selectOption({ label: "研发交付 · 5 个角色" })
    assert.equal(await d.getByLabel("团队目标").inputValue(), "verify user workflow")
    const roles = ["调研", "设计", "开发", "审查", "验收"]
    for (const [i, role] of roles.entries()) {
      assert.equal(await d.getByLabel("角色 " + (i + 1), { exact: true }).inputValue(), role)
      assert.equal(await d.getByLabel("项目", { exact: true }).nth(i).inputValue(), project)
    }
    assert.equal(posts.length, 0, "loading a preset started a run")
    await d.getByLabel("职责 2").fill("核对调研记录，提出最小修改方案。")
    await btn("启动团队").click()
    await d.getByText("5 / 5").waitFor({ timeout: 40000 })
    assert.equal(posts.length, 1)
    const { nodes } = posts[0].plan
    assert.deepEqual(nodes.map((n) => n.name), roles)
    assert.equal(nodes[1].instructions, "核对调研记录，提出最小修改方案。")
    for (const [i, n] of nodes.entries()) {
      assert.equal(n.connectorId, opts[0])
      assert.equal(n.runtimeId, nodes[0].runtimeId)
      assert.equal(n.model, nodes[0].model)
      assert.deepEqual(n.depends, i ? [nodes[i - 1].id] : [])
      assert.ok(!("simulate" in n))
    }
    p.once("dialog", (dialog) => dialog.dismiss())
    await btn("释放空闲 ACP 进程").click()
    p.once("dialog", (dialog) => dialog.accept())
    await btn("释放空闲 ACP 进程").click()
    await d.getByText("已释放 5 个空闲进程。").waitFor()
    await d.locator("summary").last().click()
    await d.getByText("branch-proof", { exact: true }).last().waitFor()
    await btn("编排").click()
    await preset.selectOption({ label: "执行与复核 · 2 个角色" })
    assert.equal(await d.getByLabel("角色 2").inputValue(), "复核")
    assert.equal(await d.getByRole("checkbox", { checked: true }).count(), 1)
    console.log("PASS editable delivery preset executed with one local agent")
    const planner = Date.now()
    await btn("让首个 Agent 拆解目标").click()
    await btn("载入建议并编辑").click({ timeout: 20000 })
    console.log("METRIC planner_ms", Date.now() - planner)
    assert.equal(await d.getByLabel("角色 1").inputValue(), "Explore")
    assert.equal(await d.getByLabel("角色 2").inputValue(), "Review")
    assert.equal(await d.getByLabel("团队目标").inputValue(), "verify user workflow")
    assert.equal(await d.getByRole("checkbox", { checked: true }).count(), 1)
    await p.setViewportSize({ width: 390, height: 844 })
    await p.waitForTimeout(600)
    if (!(await d.isVisible())) await btn("多智能体编排").click()
    await d.getByLabel("角色 1").waitFor()
    assert.equal(await d.getByLabel("团队目标").inputValue(), "verify user workflow", "goal lost on resize")
    assert.equal(await d.getByLabel("角色 2").inputValue(), "Review", "draft lost on resize")
    await d.getByRole("button", { name: "MCP 授权" }).click()
    assert.equal(await d.getByLabel("MCP 服务地址").inputValue(), base + "/api/v2/mcp")
    await d.getByRole("checkbox").first().check()
    await snap("mobile")
    await btn("生成令牌").click()
    await d.getByLabel("新令牌").waitFor()
    await btn("撤销").click()
    await d.getByLabel("新令牌").waitFor({ state: "hidden" })
    await btn("编排").click()
    await p.waitForTimeout(200)
    await snap("small")
    assert.ok(await d.evaluate((el) => el.scrollWidth <= el.clientWidth + 2))
    await p.route("**/teams/inventory", (r) => r.abort(), { times: 1 })
    await p.reload()
    await btn("多智能体编排").click()
    await btn("重新加载").click()
    await d.getByLabel("角色 1").waitFor()
    assert.equal(await d.getByLabel("角色 2").inputValue(), "Review", "draft lost on reload")
    await d.getByLabel("团队目标").fill("wait-for-stop")
    await p.route("**/teams/runs/*?after=*", (r) => r.abort(), { times: 1 })
    await btn("启动团队").click()
    await btn("重新加载").waitFor()
    await btn("重新加载").waitFor({ state: "hidden" })
    await btn("打开会话").waitFor()
    const stop = Date.now()
    await btn("停止团队").click()
    await d.locator("strong").getByText("已停止", { exact: true }).first().waitFor({ timeout: 12000 })
    console.log("METRIC stop_ms", Date.now() - stop)
    assert.equal(await d.getByRole("button", { name: "打开会话" }).count(), 1)
    await btn("复用方案").click()
    assert.equal(await d.getByLabel("团队目标").inputValue(), "wait-for-stop")
    await btn("运行").click()
    await btn("打开会话").click()
    await d.waitFor({ state: "hidden" })
    await p.getByText("branch-proof", { exact: true }).last().waitFor()
    await snap("child")
    await btn("设置").click()
    await btn("Fast").click()
    const patch = p.waitForResponse(
      (r) => r.request().method() === "PATCH" && r.url().endsWith("/runtime/selections"),
    )
    await btn("Low").click()
    const response = await patch
    assert.equal(response.status(), 200)
    const state = (await response.json()).state
    assert.equal(state.selections.effort, "low")
    assert.equal(state.selections.model, response.request().postDataJSON().selections.model)
    console.log("PASS UI change model and effort on existing ACP session")
    const composer = p.locator("textarea:visible").last()
    await composer.fill("branch-proof follow up")
    await btn("发送").click()
    await p.getByText("merged-proof", { exact: true }).last().waitFor()
    assert.equal(await composer.inputValue(), "")
    console.log("PASS UI send follow-up after stop")
    await checkCodexSettings(p, base, snap)
    console.log("PASS UI stop, reuse, child navigation, resize and refresh")
    console.log("PASS UI plan suggestion, save, cross-device handoff, read result, mobile grant and revoke")
  } finally {
    await b.close()
  }
})().catch((e) => {
  console.log(e.message.slice(0, 440))
  process.exitCode = 1
})

// Keep the browser regression independent of paid Codex execution. The API
// and SDK tests verify forwarding and application of the captured IDs.
async function checkCodexSettings(p, base, snap) {
  await p.setViewportSize({ width: 1160, height: 840 })
  // This screen simulates Codex. Do not reserve another real ACP process underneath it.
  await p.route("**/runtime-workflows/preparations", (route) => route.abort())
  await p.evaluate(() => sessionStorage.clear())
  await p.route("**/teams/inventory", async (r) => {
    const inv = await (await r.fetch()).json()
    for (const a of inv.agents) {
      a.type = "codex"
      a.name = "Codex"
    }
    return r.fulfill({ json: inv })
  })
  const models = [
    {
      id: "gpt-6.3-astra",
      displayName: "GPT-6.3-Astra",
      selectionId: null,
      metadata: { enabled: true },
      reasoningItems: ["low", "high", "max"].map((id) => ({
        id,
        displayName: id,
        selectionId: "astra-" + id,
        default: false,
        metadata: { enabled: true },
      })),
    },
    { id: "direct", displayName: "Direct model", selectionId: "direct-id", reasoningItems: [], metadata: {} },
  ]
  const permissions = [
    {
      id: "request_approval",
      selectionId: "ask",
      displayName: "Request approval",
      metadata: { i18n: { labelKey: "dashboard.new.permissionModes.requestApproval.label" } },
    },
  ]
  await p.route("**/connectors/*/runtimes/*/catalogs/model", (r) =>
    r.fulfill({ json: { catalog: { runtime: "codex", revision: 1, models } } }),
  )
  await p.route("**/connectors/*/runtimes/*/catalogs/permission", (r) =>
    r.fulfill({ json: { catalog: { runtime: "codex", revision: 1, permissions } } }),
  )
  await p.goto(base + "/")
  await p.reload()
  const skip = p.getByRole("button", { name: "暂不添加" })
  await p.getByRole("button", { name: "多智能体编排" }).first().waitFor()
  if (await skip.count()) await skip.first().click()
  await p.getByRole("button", { name: "多智能体编排" }).first().click()
  const d = p.getByRole("dialog").last()
  const field = (name) => d.getByLabel(name, { exact: true })
  await field("团队目标").fill("验证模型、推理强度与访问权限")
  for (const s of await field("项目").all()) await s.selectOption({ index: 1 })
  await field("模型").first().selectOption("gpt-6.3-astra")
  await field("推理强度").first().selectOption("high")
  await field("访问权限").first().selectOption("ask")
  await field("模型").last().selectOption("direct")
  assert.equal(await field("访问权限").last().inputValue(), "")
  await snap("codex-settings")
  const post = p.waitForRequest((req) => req.method() === "POST" && req.url().endsWith("/teams/runs"))
  await p.route("**/teams/runs", (r) => (r.request().method() === "POST" ? r.abort() : r.continue()))
  await d.getByRole("button", { name: "启动团队" }).click()
  const nodes = (await post).postDataJSON().plan.nodes
  assert.equal(nodes[0].model, "astra-high")
  assert.equal(nodes[0].permission, "ask")
  assert.equal(nodes[1].model, "direct-id")
  assert.ok(!nodes[1].permission)
  const devices = field("设备").first()
  await devices.selectOption({ index: 1 })
  assert.equal(await field("模型").first().inputValue(), "")
  assert.equal(await field("访问权限").first().inputValue(), "")
  console.log("PASS UI Codex model, reasoning, permissions and device isolation")

  // Claude offers both a direct selection and per-effort selections.
  const claude = process.env.AA_TEST_CLAUDE_CATALOG
    ? JSON.parse(require("node:fs").readFileSync(process.env.AA_TEST_CLAUDE_CATALOG, "utf8")).models
    : ["default", "opus"].map((id) => ({
        id,
        displayName: id,
        selectionId: id,
        metadata: {},
        reasoningItems: ["low", "max"].map((level) => ({
          id: level,
          displayName: level,
          selectionId: id + "-" + level,
          metadata: {},
        })),
      }))
  await p.route("**/teams/inventory", async (r) => {
    const inv = await (await r.fetch()).json()
    for (const a of inv.agents) {
      a.type = "claude"
      a.name = "Claude"
    }
    return r.fulfill({ json: inv })
  })
  await p.route("**/connectors/*/runtimes/*/catalogs/model", (r) =>
    r.fulfill({ json: { catalog: { runtime: "claude", revision: 1, models: claude } } }),
  )
  await p.evaluate(() => sessionStorage.clear())
  await p.reload()
  await p.getByRole("button", { name: "多智能体编排" }).first().waitFor()
  if (await skip.count()) await skip.first().click()
  await p.getByRole("button", { name: "多智能体编排" }).first().click()
  await field("团队目标").fill("Claude 推理强度")
  for (const s of await field("项目").all()) await s.selectOption({ index: 1 })
  await field("推理强度").first().selectOption("low")
  assert.equal(await field("模型").first().inputValue(), "default")
  await field("模型").last().selectOption("opus")
  await field("推理强度").last().selectOption("max")
  await snap("claude-settings")
  const posted = p.waitForRequest((req) => req.method() === "POST" && req.url().endsWith("/teams/runs"))
  await d.getByRole("button", { name: "启动团队" }).click()
  const saved = (await posted).postDataJSON().plan.nodes
  for (const [i, id, level] of [
    [0, "default", "low"],
    [1, "opus", "max"],
  ]) {
    assert.equal(
      saved[i].model,
      claude.find((m) => m.id === id).reasoningItems.find((e) => e.id === level).selectionId,
    )
  }
  console.log("PASS UI Claude default and explicit effort selections")
}
