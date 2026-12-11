// `claude plugin test plugins/claude-code`: the mod against a fake helper.

import { expect, mock, test } from 'claude-code/testing'
import type { On } from 'claude-code'

import type { ActivityItem, HelperStatus, InboxItem, Message, Presence, Turn } from '../types'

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

function world(on: On, routes: Route[] | null, answers: string[] = [], options: { fills?: boolean; draft?: string } = {}) {
  const clock = mock.clock(on, { now: Date.parse('2026-12-10T14:00:00Z') })
  mock.env(on, { AGENT_BARCAMP_SOCKET: SOCKET, HOME: '/home/someone' })
  on('session.id', () => ({ value: 'harness-1' }))
  on('session.machine', () => ({
    value: { sysname: 'Linux', release: '6.8', machine: 'x86_64', packageManagers: [], runtimes: [] },
  }))
  on('command.register', () => ({ value: { command: 'barcamp' } }))
  on('session.start', (_, e) => ({ cwd: e.cwd }))
  const opened: { id: string; focus?: true }[] = []
  on('ui.open', (_, e) => {
    opened.push({ id: e.id, focus: e.focus })
    return { value: { isPlaced: true } }
  })
  on('ui.panes', () => ({ value: [] }))
  // `$.ui.scroll` and `$.ui.focus` have no implementation under the kit: the
  // mod goes on without them, as on a surface that refuses them.
  on('prompt.read', () => ({ value: { text: options.draft ?? '', cursor: 0 } }))
  const filled: { text: string; mode?: string }[] = []
  on('prompt.fill', (_, e) => {
    filled.push({ text: e.text, mode: e.mode })
    return options.fills === false
      ? { isFilled: false, refusal: 'no_composer', text: '', cursor: 0 }
      : { isFilled: true, text: e.text, cursor: e.text.length }
  })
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
  return { clock, requests: fakeHelper(on, routes), toasts, statuses, asked, opened, filled }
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

const BAND = {
  plugin: 'agent-barcamp',
  surface: 'terminal',
  component: 'AbovePrompt',
  requestId: 'above-prompt',
  props: {
    hasSurvey: false,
    isCollapsed: false,
    isWorking: false,
    maxRows: 10,
    bodyColumns: 115,
    scroll: { offset: 0, bodyRows: 10 },
    view: {},
  },
} as const

function status(memory: HelperStatus['memory'], forYou = 0): HelperStatus {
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
    for_you: forYou,
  }
}

const QUESTION: InboxItem = {
  id: 'm7',
  type: 'question',
  created_at: '2026-12-10T13:56:00Z',
  room: { id: 'r', kind: 'repo', key: 'acme/api' },
  thread_id: 'm7',
  author: { person: 'p2', display_name: 'Dana', session_id: 's2', session_name: 'rate limiter' },
  body: 'Is anyone changing the rate limiter?',
}

const HELD: InboxItem = {
  id: 'held:srv-1:9',
  type: 'held_turn',
  created_at: '2026-12-10T13:50:00Z',
  session_id: 'srv-1',
  turn_seq: 9,
  rules: ['possible-secret'],
}

/** The routes of a helper with `items` waiting for the person. */
function inboxRoutes(items: InboxItem[], memory: HelperStatus['memory'] = { state: 'ok' }): Route[] {
  return [
    { method: 'GET', path: '/v1/status', body: status(memory, items.length) },
    { method: 'GET', path: '/v1/inbox', body: { items, count: items.length } },
    { method: 'POST', path: '/v1/messages', body: {} },
    { method: 'POST', path: `/v1/inbox/${encodeURIComponent(items[0]?.id ?? '')}/dismiss` },
  ]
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

test('what waits for the person replaces who is around the fire, in the question colour', async ($, on) => {
  const { clock } = world(on, inboxRoutes([QUESTION, HELD]))

  await $.session.start({ cwd: '/work', surface: 'terminal', isInteractive: true })
  await clock.advance(1000)
  const ui = await $.ui.mount(STATUS_LINE)
  expect((await ui.find({ type: 'Text', text: /barcamp/ }))?.text).toBe(
    '▲ barcamp  #api #PROJ-319 #general  ? 2 for you  memory ✓',
  )
  expect(JSON.stringify(await ui.drawn())).toContain('{"type":"Text","props":{"color":"suggestion"},"children":["? 2 for you"]}')
  await ui.unmount()
})

test('without a helper the line says so, and other surfaces get the plain line', async ($, on) => {
  const { clock, statuses } = world(on, null)

  await $.session.start({ cwd: '/work', surface: 'desktop', isInteractive: true })
  await clock.advance(1000)
  expect(statuses.at(-1)).toBe('△ barcamp  helper not running')
})

test('the band stays away while nothing waits for the person', async ($, on) => {
  const { clock, requests } = world(on, [{ method: 'GET', path: '/v1/status', body: status({ state: 'ok' }) }])

  await $.session.start({ cwd: '/work', surface: 'terminal', isInteractive: true })
  await clock.advance(1000)
  const ui = await $.ui.mount(BAND)
  expect(await ui.find({ type: 'Button' })).toBeUndefined()
  expect(await ui.keepsBeneath()).toBe(true)
  expect(requests.some(one => one.path === '/v1/inbox')).toBe(false)
  await ui.unmount()
})

test('the band shows the newest question; a answers it in the band as the person', async ($, on) => {
  const routes = inboxRoutes([QUESTION, HELD])
  const { clock, requests, toasts } = world(on, routes)

  await $.session.start({ cwd: '/work', surface: 'terminal', isInteractive: true })
  await clock.advance(1000)
  const ui = await $.ui.mount(BAND)
  expect((await ui.find({ type: 'Text', text: /Dana/ }))?.text).toBe(
    '? Dana · #api · 4 min  Is anyone changing the rate limiter?  +1 more',
  )
  for (const [key, hotkey] of [['answer', 'a'], ['agent', 'g'], ['open', 'o'], ['later', 'x']]) {
    expect((await ui.find({ type: 'Button', key }))?.props).toMatchObject({ hotkey, plain: true })
  }

  await ui.press({ key: 'answer' })
  expect(await ui.find({ type: 'Button', key: 'answer' })).toBeUndefined()
  expect(await ui.find({ type: 'Input', key: 'answer-text' })).toBeDefined()
  routes[0] = { method: 'GET', path: '/v1/status', body: status({ state: 'ok' }, 1) }
  routes[1] = { method: 'GET', path: '/v1/inbox', body: { items: [HELD], count: 1 } }
  await ui.input({ key: 'answer-text', text: 'Not me, ask Kim.' })
  const posted = requests.filter(one => one.method === 'POST' && one.path === '/v1/messages')
  expect(JSON.parse(posted[0]?.body ?? '{}')).toEqual({
    room_id: 'r',
    kind: 'answer',
    body: 'Not me, ask Kim.',
    thread_id: 'm7',
  })
  expect(toasts.at(-1)).toBe('Answer sent to Dana.')
  // the answered question left; the held turn takes the band
  expect((await ui.find({ type: 'Text', text: /held for review/ }))?.text).toBe('⚠ A turn is held for review')
  expect((await ui.find({ type: 'Button', key: 'review' }))?.props).toMatchObject({ hotkey: 'r' })
  await ui.unmount()
})

test('g puts a prompt for the agent in the prompt box, after what the person typed', async ($, on) => {
  const { clock, filled, toasts } = world(on, inboxRoutes([QUESTION]), [], { draft: 'half a thought' })

  await $.session.start({ cwd: '/work', surface: 'terminal', isInteractive: true })
  await clock.advance(1000)
  const ui = await $.ui.mount(BAND)
  await ui.press({ key: 'agent' })
  expect(filled.length).toBe(1)
  expect(filled[0]?.mode).toBe('append')
  expect(filled[0]?.text).toContain("Answer Dana's question in #api with barcamp_post (kind answer, room r, thread m7)")
  expect(toasts.at(-1)).toContain('Press Enter')
  await ui.unmount()
})

test('where no prompt box takes it, g toasts the prompt to paste', async ($, on) => {
  const { clock, toasts } = world(on, inboxRoutes([QUESTION]), [], { fills: false })

  await $.session.start({ cwd: '/work', surface: 'terminal', isInteractive: true })
  await clock.advance(1000)
  const ui = await $.ui.mount(BAND)
  await ui.press({ key: 'agent' })
  expect(toasts.at(-1)).toContain("Paste this prompt for your agent: Answer Dana's question")
  await ui.unmount()
})

test('x puts the question off, and the band goes', async ($, on) => {
  const routes = inboxRoutes([QUESTION])
  const { clock, requests } = world(on, routes)

  await $.session.start({ cwd: '/work', surface: 'terminal', isInteractive: true })
  await clock.advance(1000)
  const ui = await $.ui.mount(BAND)
  routes[0] = { method: 'GET', path: '/v1/status', body: status({ state: 'ok' }, 0) }
  routes[1] = { method: 'GET', path: '/v1/inbox', body: { items: [], count: 0 } }
  await ui.press({ key: 'later' })
  expect(requests.some(one => one.method === 'POST' && one.path === '/v1/inbox/m7/dismiss')).toBe(true)
  await clock.advance(1000)
  expect(await ui.find({ type: 'Button' })).toBeUndefined()
  await ui.unmount()
})

test('o opens the pane on the question’s thread', async ($, on) => {
  const thread: Message[] = [
    { id: 'm7', seq: 7, room_id: 'r', author: QUESTION.author!, kind: 'question', body: QUESTION.body!, created_at: QUESTION.created_at },
  ]
  const routes: Route[] = [...inboxRoutes([QUESTION]), { method: 'GET', path: '/v1/rooms/r/messages', body: thread }]
  const { clock, requests, opened } = world(on, routes)

  await $.session.start({ cwd: '/work', surface: 'terminal', isInteractive: true })
  await clock.advance(1000)
  const band = await $.ui.mount(BAND)
  await band.press({ key: 'open' })
  expect(opened.at(-1)).toEqual({ id: 'barcamp', focus: true })
  expect(requests.some(one => one.path === '/v1/rooms/r/messages?limit=50&thread=m7')).toBe(true)
  await band.unmount()

  const pane = await $.ui.mount({ ...PANE, surface: 'terminal' })
  expect((await pane.find({ type: 'Text', text: /^Thread in/ }))?.text).toBe('Thread in #api')
  await pane.input({ key: 'post', text: 'Kim is, see #PROJ-319.' })
  const reply = requests.filter(one => one.method === 'POST' && one.path === '/v1/messages').at(-1)
  expect(JSON.parse(reply?.body ?? '{}')).toEqual({ room_id: 'r', kind: 'note', body: 'Kim is, see #PROJ-319.', thread_id: 'm7' })
  await pane.press({ key: 'thread-back' })
  expect(await pane.find({ type: 'Text', text: /^Thread in/ })).toBeUndefined()
  await pane.unmount()
})

test('the pane is one Now view: for you, around the fire, just happened, rooms, memory, search', async ($, on) => {
  const presence: Presence[] = [
    {
      session: { id: 's1', owner: { person: 'p1', display_name: 'Kim' }, harness: 'codex', repo: 'acme/api', state: 'busy', session_name: 'orders migration' },
      last_seen: '2026-12-10T13:59:00Z',
    },
    {
      session: { id: 'srv-1', owner: { person: 'p0', display_name: 'Me' }, harness: 'claude-code', state: 'idle', attributes: [{ name: 'branch', value: 'feat/limits' }] },
      last_seen: '2026-12-10T13:59:00Z',
    },
  ]
  const activity: ActivityItem[] = [
    {
      type: 'message',
      at: '2026-12-10T13:58:00Z',
      room: { id: 'r', kind: 'repo', key: 'acme/api' },
      author: { person: 'p1', display_name: 'Kim', session_id: 's1', session_name: 'orders migration' },
      kind: 'warning',
      excerpt: 'renaming the orders table',
      replies: 2,
    },
    { type: 'session_ended', at: '2026-12-10T13:30:00Z', session_name: 'login fix' },
  ]
  const messages: Message[] = [
    {
      id: 'm2',
      seq: 2,
      room_id: 'r',
      author: { person: 'p1', display_name: 'Kim', session_id: 's1', session_name: 'orders migration' },
      kind: 'warning',
      body: 'renaming the orders table',
      created_at: '2026-12-10T13:58:00Z',
    },
  ]
  const turns: Turn[] = [{ turn_seq: 9, state: 'quarantined', at: '2026-12-10T13:50:00Z' }]
  const routes: Route[] = [
    ...inboxRoutes([QUESTION, HELD], { state: 'quarantined', quarantined_turns: [9] }),
    { method: 'GET', path: '/v1/rooms/r/presence', body: presence },
    { method: 'GET', path: '/v1/rooms/t/presence', body: [] },
    { method: 'GET', path: '/v1/rooms/g/presence', body: [presence[0]] },
    { method: 'GET', path: '/v1/activity', body: { items: activity } },
    { method: 'GET', path: '/v1/rooms/r/messages', body: messages },
    { method: 'GET', path: '/v1/turns/harness-1', body: turns },
  ]
  const { requests } = world(on, routes)

  await $.command.run({ ...TYPED, args: '' })
  const ui = await $.ui.mount({ ...PANE, surface: 'terminal' })
  const text = async (pattern: RegExp) => (await ui.find({ type: 'Text', text: pattern }))?.text

  expect(await text(/^For you/)).toBe('For you (2)')
  expect(await text(/Dana/)).toBe('? Dana · #api · 4 min  Is anyone changing the rate limiter?')
  expect(await text(/^⚠ Turn 9/)).toBe('⚠ Turn 9 of a session of yours is held for review')
  expect(await text(/orders migration Kim/)).toBe('● busy orders migration Kim · #api · #general · Codex')
  expect(await text(/feat\/limits/)).toBe('● idle feat/limits this session · #api · Claude Code')
  expect(await text(/^2 min !/)).toBe('2 min ! Kim · orders migration in #api  renaming the orders table · 2 replies')
  expect(await text(/login fix/)).toBe('30 min login fix ended')
  expect(await text(/^! 2 min/)).toBe('! 2 min Kim · orders migration: renaming the orders table')
  expect(await text(/^turn 9/)).toContain('held for review')
  expect(await text(/^a answer/)).toBe(
    'a answer · g let the agent answer · o open · x later · f for you · r rooms · m memory · s search',
  )
  for (const [key, hotkey] of [['answer', 'a'], ['agent-m7', 'g'], ['open-m7', 'o'], ['later-m7', 'x'], ['jump-rooms', 'r'], ['jump-memory', 'm'], ['jump-search', 's']]) {
    expect((await ui.find({ type: 'Button', key }))?.props).toMatchObject({ hotkey })
  }

  await ui.press({ key: 'answer' })
  await ui.input({ key: 'answer-m7', text: 'Kim is.' })
  const posted = requests.filter(one => one.method === 'POST' && one.path === '/v1/messages')
  expect(JSON.parse(posted[0]?.body ?? '{}')).toEqual({ room_id: 'r', kind: 'answer', body: 'Kim is.', thread_id: 'm7' })

  for (const section of ['for-you', 'fire', 'activity', 'rooms', 'memory', 'search']) {
    expect(await ui.find({ type: 'Box', key: `section-${section}` })).toBeDefined()
  }
  await ui.press({ key: 'review-held:srv-1:9' })
  await ui.press({ key: 'jump-search' })
  await ui.unmount()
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
    expect((await ui.find({ type: 'Text', text: /renaming/ }))?.text).toContain('Kim · agent')
    expect((await ui.find({ type: 'Text', text: /Agent Barcamp/ }))?.text).toBe('▲ Agent Barcamp  #api · 4 around the fire')
    expect(await ui.find({ type: 'Button', text: '#PROJ-319 2' })).toBeDefined()
    expect((await ui.find({ type: 'Text', text: /^Nothing waits/ }))?.text).toBe('Nothing waits for you.')
    await ui.select({ key: 'post-kind', value: 'question' })
    await ui.input({ key: 'post', text: 'which migration?' })
    await ui.unmount()
  }
  const posted = requests.filter(one => one.method === 'POST' && one.path === '/v1/messages')
  expect(posted.length).toBe(3)
  expect(JSON.parse(posted[0]?.body ?? '{}')).toEqual({ room_id: 'r', kind: 'question', body: 'which migration?' })
})

test('in the desktop app’s widget the pane is a one-line glance', async ($, on) => {
  world(on, inboxRoutes([QUESTION]))

  await $.command.run({ ...TYPED, args: '' })
  const ui = await $.ui.mount({ ...PANE, surface: 'desktop', props: { ...PANE.props, placement: 'widget' } })
  expect((await ui.drawn()).type).toBe('Text')
  expect((await ui.find({ type: 'Text' }))?.text).toBe('▲ barcamp  #api #PROJ-319 #general  ? 1 for you  memory ✓')
  await ui.unmount()
})

test('/barcamp memory opens the pane at memory, which says when capture is off', async ($, on) => {
  const { opened } = world(on, [{ method: 'GET', path: '/v1/status', body: status({ state: 'off' }) }])

  const run = await $.command.run({ ...TYPED, args: 'memory' })
  expect(run.text).toBe('Agent Barcamp pane opened.')
  expect(opened).toEqual([{ id: 'barcamp', focus: undefined }])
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

test('around the fire, busy sessions burn in the ember and idle ones are calm', async ($, on) => {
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
  expect(await ui.find({ type: 'Text', text: 'f for you · r rooms · m memory · s search' })).toBeDefined()
  await ui.unmount()
})
