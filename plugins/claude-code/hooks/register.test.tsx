// `claude plugin test plugins/claude-code`: the mod against a fake helper.

import { expect, mock, test } from 'claude-code/testing'
import type { On } from 'claude-code'

import type { HelperStatus, Message, Presence, Turn } from '../types'

const SOCKET = '/run/user/1000/agent-barcamp/agent.sock'

type Route = { method: string; path: string; status?: number; body?: unknown }

/**
 * A fake helper on the socket: answers each request from `routes` by method
 * and path (query left off), records every request, and refuses everything
 * when `routes` is null, as a socket with nothing listening does.
 */
function fakeHelper(on: On, routes: Route[] | null) {
  const requests: { method: string; path: string; body?: string }[] = []
  on('http.fetch', (_, e) => {
    const url = new URL(e.url)
    const method = e.init?.method ?? 'GET'
    requests.push({ method, path: url.pathname + url.search, body: e.init?.body as string | undefined })
    if (routes === null || e.init?.socketPath !== SOCKET) throw new Error('connect ENOENT')
    const route = routes.find(one => one.method === method && one.path === url.pathname)
    const status = route ? (route.status ?? 200) : 404
    const text = route?.body === undefined ? '' : JSON.stringify(route.body)
    return { value: { status, ok: status < 300, headers: {}, text } }
  })
  return requests
}

function world(on: On, routes: Route[] | null, answers: string[] = []) {
  const clock = mock.clock(on, { now: Date.parse('2026-12-10T14:00:00Z') })
  mock.env(on, { AGENT_BARCAMP_SOCKET: SOCKET, HOME: '/home/someone' })
  on('session.id', () => ({ value: 'harness-1' }))
  on('session.machine', () => ({
    value: { sysname: 'Linux', release: '6.8', machine: 'x86_64', packageManagers: [], runtimes: [] },
  }))
  on('command.register', () => ({ value: { command: 'barcamp' } }))
  on('session.start', (_, e) => ({ cwd: e.cwd }))
  on('ui.open', () => ({ value: { isPlaced: true } }))
  on('ui.panes', () => ({ value: [] }))
  const toasts: string[] = []
  on('ui.toast', (_, e) => {
    toasts.push(e.text)
    return { value: undefined }
  })
  const statuses: (string | undefined)[] = []
  on('ui.status', (_, e) => {
    statuses.push(e.text)
    return { value: undefined }
  })
  const asked: string[] = []
  // `$.ui.ask` is a call of the AskUserQuestion tool.
  on('tool.call', { tool: 'AskUserQuestion' }, (_, e) => {
    const question = e.questions[0]?.question ?? ''
    asked.push(question)
    return { result: { questions: e.questions, answers: { [question]: answers.shift() ?? 'Cancel' } } }
  })
  return { clock, requests: fakeHelper(on, routes), toasts, statuses, asked }
}

/** `/barcamp <args>` as the person types it at the terminal. */
const TYPED = {
  command: 'barcamp',
  origin: { kind: 'composer' },
  presentation: { isFullscreen: true, columns: 160 },
} as const

const STATUS_LINE = {
  plugin: 'agent-barcamp',
  surface: 'terminal',
  component: 'StatusLine',
  requestId: 'status',
  props: { text: null, isManaged: false, isWorking: false, maxRows: 5, columns: 120 },
} as const

const PANE = {
  plugin: 'agent-barcamp',
  component: 'Pane',
  requestId: 'barcamp',
  props: {
    title: 'Agent Barcamp',
    isFocused: false,
    bodyColumns: 80,
    placement: 'dock',
    scroll: { offset: 0, bodyRows: 30 },
    view: {},
  },
} as const

function status(memory: HelperStatus['memory']): HelperStatus {
  return {
    connected: true,
    session_id: 'srv-1',
    // in the order the helper gives them, as configured
    rooms: [
      { id: 'r', kind: 'repo', key: 'acme/api', online: 4 },
      { id: 't', kind: 'task', key: 'PROJ-319', online: 2 },
      { id: 'g', kind: 'general', key: 'general', online: 9 },
    ],
    online: 4,
    memory,
  }
}

test('the terminal status line follows the helper and toasts a failure once', async ($, on) => {
  let current = status({ state: 'pending', pending_turn: 12, upload_in_seconds: 100 })
  const routes: Route[] = [{ method: 'GET', path: '/v1/status', body: current }]
  const { clock, toasts, requests } = world(on, routes)

  await $.session.start({ cwd: '/work', surface: 'terminal', isInteractive: true })
  await clock.advance(1000)
  const ui = await $.ui.mount(STATUS_LINE)
  expect((await ui.find({ type: 'Text', text: /barcamp/ }))?.text).toBe(
    '▲ barcamp  #api #PROJ-319 #general  ●●●● 4 around the fire  memory ↑ turn 12 in 1:40',
  )
  expect(requests[0]?.path).toBe('/v1/status?harness_session_id=harness-1')

  current = status({ state: 'failed', queued: 3 })
  routes[0] = { method: 'GET', path: '/v1/status', body: current }
  await clock.advance(3000)
  expect((await ui.find({ type: 'Text', text: /barcamp/ }))?.text).toContain('memory ⚠ 3 queued')
  expect(toasts.length).toBe(1)
  expect(toasts[0]).toContain('3 turns queued')
  await ui.unmount()
})

test('without a helper the line says so, and other surfaces get the plain line', async ($, on) => {
  const { clock, statuses } = world(on, null)

  await $.session.start({ cwd: '/work', surface: 'desktop', isInteractive: true })
  await clock.advance(1000)
  expect(statuses.at(-1)).toBe('△ barcamp  helper not running')
})

test('the pane shows room history and posts as the person, on every surface', async ($, on) => {
  const messages: Message[] = [
    {
      id: 'm2',
      seq: 2,
      room_id: 'r',
      author: { person: 'p2', display_name: 'Kim', session_id: 's2' },
      kind: 'warning',
      body: 'renaming the orders table',
      created_at: '2026-12-10T13:59:00Z',
    },
  ]
  const routes: Route[] = [
    { method: 'GET', path: '/v1/status', body: status({ state: 'ok', last_upload: '2026-12-10T13:58:00Z' }) },
    { method: 'GET', path: '/v1/rooms/r/messages', body: messages },
    { method: 'POST', path: '/v1/messages', body: {} },
  ]
  const { requests } = world(on, routes)

  await $.command.run({ ...TYPED, args: '' })
  for (const surface of ['terminal', 'desktop', 'vscode'] as const) {
    const ui = await $.ui.mount({ ...PANE, surface })
    expect((await ui.find({ type: 'Text', text: /renaming/ }))?.text).toContain('Kim')
    expect((await ui.find({ type: 'Text', text: /Agent Barcamp/ }))?.text).toBe('▲ Agent Barcamp  #api · 4 around the fire')
    expect(await ui.find({ type: 'Button', text: '#PROJ-319 2' })).toBeDefined()
    await ui.input({ key: 'post', text: 'which migration?' })
    await ui.unmount()
  }
  const posted = requests.filter(one => one.method === 'POST' && one.path === '/v1/messages')
  expect(posted.length).toBe(3)
  expect(JSON.parse(posted[0]?.body ?? '{}')).toEqual({ room_id: 'r', kind: 'note', body: 'which migration?' })
})

test('the memory tab says when capture is off', async ($, on) => {
  world(on, [{ method: 'GET', path: '/v1/status', body: status({ state: 'off' }) }])

  await $.command.run({ ...TYPED, args: 'memory' })
  const ui = await $.ui.mount({ ...PANE, surface: 'desktop' })
  expect(await ui.find({ type: 'Text', text: /Memory capture is not enabled/ })).toBeDefined()
  await ui.unmount()
})

test('deleting a turn asks first, and a cancel deletes nothing', async ($, on) => {
  const turns: Turn[] = [{ turn_seq: 12, state: 'pending', at: '2026-12-10T13:59:00Z', upload_in_seconds: 90 }]
  const routes: Route[] = [
    { method: 'GET', path: '/v1/status', body: status({ state: 'pending', pending_turn: 12, upload_in_seconds: 90 }) },
    { method: 'GET', path: '/v1/turns/harness-1', body: turns },
    { method: 'DELETE', path: '/v1/turns/harness-1/12' },
    { method: 'POST', path: '/v1/turns/harness-1/12/hold' },
  ]
  const { requests, asked } = world(on, routes, ['Cancel', 'Delete'])

  await $.command.run({ ...TYPED, args: 'memory' })
  const ui = await $.ui.mount({ ...PANE, surface: 'terminal' })
  expect((await ui.find({ type: 'Text', text: /^turn 12/ }))?.text).toContain('waits 1:30')

  await ui.press({ key: 'hold-12' })
  await ui.press({ key: 'delete-12' })
  expect(requests.some(one => one.method === 'DELETE')).toBe(false)
  await ui.press({ key: 'delete-12' })
  expect(requests.filter(one => one.method === 'DELETE').map(one => one.path)).toEqual(['/v1/turns/harness-1/12'])
  expect(requests.some(one => one.method === 'POST' && one.path === '/v1/turns/harness-1/12/hold')).toBe(true)
  expect(asked.length).toBe(2)
  await ui.unmount()
})

test('/barcamp private and join go to the helper', async ($, on) => {
  const routes: Route[] = [
    { method: 'GET', path: '/v1/status', body: status({ state: 'ok' }) },
    { method: 'POST', path: '/v1/sessions/harness-1/private' },
    { method: 'POST', path: '/v1/rooms/join', body: {} },
  ]
  const { requests } = world(on, routes)

  const off = await $.command.run({ ...TYPED, args: 'private' })
  expect(off.text).toContain('private')
  const joined = await $.command.run({ ...TYPED, args: 'join task PROJ-7' })
  expect(joined.text).toBe('Joined task room PROJ-7.')
  const join = requests.find(one => one.path === '/v1/rooms/join')
  expect(JSON.parse(join?.body ?? '{}')).toEqual({ session_id: 'srv-1', kind: 'task', key: 'PROJ-7' })
})

test('a workstation that is not signed in says so on the status line', async ($, on) => {
  const notEnrolled: HelperStatus = {
    connected: false,
    rooms: [],
    online: 0,
    memory: { state: 'off' },
    enrolment: { state: 'not_enrolled' },
  }
  const { clock } = world(on, [{ method: 'GET', path: '/v1/status', body: notEnrolled }])

  await $.session.start({ cwd: '/work', surface: 'terminal', isInteractive: true })
  await clock.advance(1000)
  const ui = await $.ui.mount(STATUS_LINE)
  expect((await ui.find({ type: 'Text', text: /barcamp/ }))?.text).toBe('△ barcamp  not signed in · /barcamp enrol')
  await ui.unmount()
})

test('/barcamp enrol asks the helper to sign the workstation in', async ($, on) => {
  const routes: Route[] = [
    {
      method: 'POST',
      path: '/v1/enrol',
      status: 202,
      body: {
        state: 'enrolling',
        server: 'https://barcamp.example.org',
        sign_in_url: 'https://id.example.org/authorize?client_id=barcamp',
      },
    },
  ]
  const { requests } = world(on, routes)

  const usage = await $.command.run({ ...TYPED, args: 'enrol' })
  expect(usage.text).toContain('/barcamp enrol <server URL>')
  expect(requests.some(one => one.path === '/v1/enrol')).toBe(false)

  const started = await $.command.run({ ...TYPED, args: 'enrol https://barcamp.example.org' })
  expect(started.text).toContain('browser')
  expect(started.text).toContain('https://id.example.org/authorize?client_id=barcamp')
  const posted = requests.find(one => one.method === 'POST' && one.path === '/v1/enrol')
  expect(JSON.parse(posted?.body ?? '{}')).toEqual({ server: 'https://barcamp.example.org' })

  routes[0] = {
    method: 'POST',
    path: '/v1/enrol',
    status: 409,
    body: { code: 'enrolled_elsewhere', message: 'enrolled with https://old.example.org; pass replace' },
  }
  const refused = await $.command.run({ ...TYPED, args: 'enrol https://barcamp.example.org' })
  expect(refused.text).toContain('enrolled with https://old.example.org')

  await $.command.run({ ...TYPED, args: 'enrol https://barcamp.example.org replace' })
  const replaced = requests.filter(one => one.method === 'POST' && one.path === '/v1/enrol').at(-1)
  expect(JSON.parse(replaced?.body ?? '{}')).toEqual({ server: 'https://barcamp.example.org', replace: true })
})

test('the online tab shows busy sessions by the fire and idle ones calm', async ($, on) => {
  const presence: Presence[] = [
    { session: { id: 's1', owner: { person: 'p1', display_name: 'Kim' }, harness: 'codex', repo: 'acme/api', state: 'busy' }, last_seen: '2026-12-10T13:59:00Z' },
    { session: { id: 's2', owner: { person: 'p2', display_name: 'Lee' }, harness: 'claude-code', state: 'idle' }, last_seen: '2026-12-10T13:59:00Z' },
  ]
  world(on, [
    { method: 'GET', path: '/v1/status', body: status({ state: 'ok' }) },
    { method: 'GET', path: '/v1/rooms/r/presence', body: presence },
    { method: 'GET', path: '/v1/rooms/t/presence', body: [] },
    { method: 'GET', path: '/v1/rooms/g/presence', body: [] },
  ])

  await $.command.run({ ...TYPED, args: 'online' })
  const ui = await $.ui.mount({ ...PANE, surface: 'terminal' })
  const drawn = JSON.stringify(await ui.drawn())
  expect(drawn).toContain('{"type":"Text","props":{"color":"#E8833A"},"children":["● busy"]}')
  expect(drawn).toContain('{"type":"Text","props":{"color":"success"},"children":["● idle"]}')
  expect(await ui.find({ type: 'Text', text: 'r rooms · o online · m memory · s search' })).toBeDefined()
  await ui.unmount()
})
