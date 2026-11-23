'use strict'

const heading = document.getElementById('heading')
const notice = document.getElementById('notice')
const errorBox = document.getElementById('error')
const form = document.getElementById('login')
const submit = document.getElementById('sign-in')
const consent = document.getElementById('consent')
const approve = document.getElementById('approve')
const deny = document.getElementById('deny')
const clientNames = {
  'agents-anywhere-dsh-plugin': 'DSH 插件',
  'agents-anywhere-mobile': 'Agents Anywhere 手机端',
  'agents-anywhere-desktop': 'Agents Anywhere 桌面端',
}
const [screen, query] = location.hash.slice(1).split('?')
const params = new URLSearchParams(query)
const isOAuth = ['/plugin-oauth', '/mobile-oauth', '/desktop-oauth'].includes(screen)
const clientID = params.get('client_id') || ''
const client = Object.hasOwn(clientNames, clientID) ? clientNames[clientID] : ''
let auth
let bootstrap = false

function show(target, value) {
  target.textContent = value
  target.hidden = !value
}

async function api(path, { payload, token } = {}) {
  const headers = {}
  if (payload) headers['Content-Type'] = 'application/json'
  if (token) headers.Authorization = 'Bearer ' + token
  const response = await fetch('/api/v2' + path, {
    method: payload ? 'POST' : 'GET',
    headers,
    body: payload ? JSON.stringify(payload) : undefined,
    cache: 'no-store',
  })
  const data = await response.json()
  if (!response.ok) throw new Error(typeof data.detail === 'string' ? data.detail : '请求失败，请检查输入。')
  return data
}

async function initialize() {
  if (isOAuth && !client) {
    show(errorBox, '无法识别申请授权的应用。')
    return
  }
  const config = await api('/auth/config')
  bootstrap = config.needsBootstrap
  if (bootstrap) {
    heading.textContent = '创建第一个管理员'
    document.getElementById('display').hidden = false
    document.getElementById('setup').hidden = false
    form.elements.namedItem('displayName').required = true
    form.elements.namedItem('setupToken').required = true
    form.elements.namedItem('password').autocomplete = 'new-password'
    submit.textContent = '创建管理员'
  }
  if (isOAuth) show(notice, client + ' 申请连接到 ' + location.host + '。')
  form.hidden = false
}

form.addEventListener('submit', async (event) => {
  event.preventDefault()
  show(errorBox, '')
  submit.disabled = true
  try {
    const payload = Object.fromEntries(new FormData(form))
    auth = await api(bootstrap ? '/auth/register' : '/auth/login', { payload })
    form.reset()
    form.hidden = true
    if (isOAuth) {
      document.getElementById('request').textContent =
        '以 ' + auth.displayName + ' 的身份允许 ' + client + ' 访问此账号？'
      consent.hidden = false
    } else {
      show(notice, '已登录为 ' + auth.displayName + '。')
    }
  } catch (error) {
    show(errorBox, error.message)
  } finally {
    submit.disabled = false
  }
})

async function decide(approved) {
  show(errorBox, '')
  approve.disabled = deny.disabled = true
  try {
    const payload = {}
    for (const key of ['response_type', 'client_id', 'redirect_uri', 'code_challenge', 'code_challenge_method', 'scope', 'state']) {
      if (params.has(key)) payload[key] = params.get(key)
    }
    payload.approved = approved
    const result = await api('/oauth/authorize', { payload, token: auth.accessToken })
    location.assign(result.redirectUrl)
  } catch (error) {
    show(errorBox, error.message)
    approve.disabled = deny.disabled = false
  }
}

approve.addEventListener('click', () => decide(true))
deny.addEventListener('click', () => decide(false))
initialize().catch((error) => show(errorBox, error.message))
