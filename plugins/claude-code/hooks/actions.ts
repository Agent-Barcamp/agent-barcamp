// What the pane, the band and the /barcamp command do through the helper.

import type { EngineInterface } from 'claude-code'

import type {
  OptOut,
  Exchange,
  EnrolStatus,
  HelperStatus,
  Inbox,
  InboxItem,
  Message,
  MessagePage,
  PaneData,
  Room,
  Responsibility,
  Session,
  SearchHit,
  Seat,
  Section,
  Snapshot,
  Turn,
} from '../types'
import { agentMayAnswer, agentPrompt, decisionPrompt, namedRooms, plain, questionAt, ruleNames, sessionFields, statusSegments } from './format'
import { threadURL } from './rows'
import { enc, settingsPath } from './helper'
import type { FormatOptions } from './format'
import type { Helper, Reply } from './helper'
import {
  bind,
  getDismissed,
  getInbox,
  getPane,
  getRoom,
  getSelected,
  getSnapshot,
  getThread,
  getToasted,
  noHelper,
  setDismissed,
  setInbox,
  setRoom,
  setSelected,
  setSnapshot,
  setThread,
  setToasted,
  updatePane,
} from './session'

export const PANE_ID = 'barcamp'

/** Milliseconds after which the band reads the inbox again although its size stayed. */
const INBOX_MAX_AGE = 30_000

/** Milliseconds the band offers to bring a dismissed question back. */
const UNDO_FOR = 15_000

/** Milliseconds between two attempts to register this session with the helper. */
const REGISTER_EVERY = 30_000

/** What the person reads where the helper does not answer, with what to do. */
export const HELPER_DOWN =
  'The Agent Barcamp helper is not running on this machine. It starts with the next session; ' +
  "to start it now, run `agent-barcamp agent` from the plugin's bin folder. Troubleshooting: " +
  'https://github.com/Agent-Barcamp/agent-barcamp/blob/main/docs/plugins.md#troubleshooting'

/** What the person reads while Agent Barcamp is switched off. */
export const SWITCHED_OFF =
  'Agent Barcamp is off: sessions join no rooms, get no messages and keep no memory. /barcamp on turns it back on.'

/** How many messages the pane lists, and reads of each joined room. */
export const MESSAGES_SHOWN = 30

/** Milliseconds after which a room is read again although nothing new was written there, so a deletion shows. */
const ROOM_MAX_AGE = 30_000

/** Whether a poll since this module loaded found the helper connected. */
let connectedOnce = false

/** When this session last asked the helper to register it, in clock milliseconds. */
let registeredAt = Number.NEGATIVE_INFINITY

/** One poll of `GET /v1/status`; returns the snapshot it stored. */
export async function poll($: EngineInterface): Promise<Snapshot> {
  const { helper, harnessSessionId } = await bind($)
  const reply = await helper.call<HelperStatus>(
    'GET',
    `/v1/status?harness_session_id=${enc(harnessSessionId)}`,
  )
  const at = await $.clock.now()
  if (reply.kind === 'ok' && reply.data?.connected) connectedOnce = true
  const next: Snapshot =
    reply.kind === 'ok'
      ? { reason: 'ok', status: reply.data, at, connectedOnce, opt_out: reply.data?.opt_out }
      : reply.kind === 'absent'
        ? { ...noHelper(), opt_out: await localOptOut($) }
        : { reason: 'error', status: null, at }
  const previous = await getSnapshot($)
  // An unchanged absence draws nothing new; a status is stored each time so
  // the countdown restarts from the helper's figure.
  if (next.reason === 'ok' || next.reason !== previous.reason || !!next.opt_out?.off !== !!previous.opt_out?.off) {
    await setSnapshot($, next)
  }
  await syncInbox($, next.status)
  const dismissed = await getDismissed($)
  if (dismissed !== null && at >= dismissed.until) await setDismissed($, null)
  await toastOnce($, next)
  await ensureRegistered($, next.status)
  return next
}

/**
 * The workstation's own switches, read from its settings while no helper
 * runs: switched off, the hooks start none.
 */
async function localOptOut($: EngineInterface): Promise<OptOut | undefined> {
  try {
    const settings = JSON.parse(await $.fs.read(await settingsPath($))) as { enabled?: unknown; memory?: unknown }
    return { off: settings.enabled === false, memory_off: settings.memory === 'off' }
  } catch {
    return undefined
  }
}

/**
 * Flips one of the person's switches with the helper binary's own command
 * (`agent-barcamp off|on|private always|default`), which writes the
 * workstation settings and the account's preference, and says what it did.
 */
export async function flip($: EngineInterface, args: readonly string[]): Promise<string> {
  let result
  try {
    result = await $.process.run([`${$.plugin.root}/bin/agent-barcamp`, ...args])
  } catch (error) {
    return `agent-barcamp ${args.join(' ')} did not run: ${String(error)}`
  }
  if (result.exitCode !== 0) return result.stderr.trim() || `agent-barcamp ${args.join(' ')} failed.`
  if (args[0] === 'private' && args[1] === 'always') {
    // this session too, from its next turn
    const { helper, harnessSessionId } = await bind($)
    await helper.call('POST', `/v1/sessions/${enc(harnessSessionId)}/private`, { private: true })
  }
  await poll($)
  return result.stdout.trim()
}

/**
 * Registers this session with the helper once the workstation signs in, or
 * is signed in, and the helper does not know the session: a session that
 * started before the sign-in, in which the person typed /barcamp enrol, or
 * whose sign-in ran elsewhere, would otherwise never join its rooms.
 */
async function ensureRegistered($: EngineInterface, status: HelperStatus | null): Promise<void> {
  const state = status?.enrolment?.state
  if (status === null || status.session_id || (state !== 'enrolled' && state !== 'enrolling')) return
  const at = await $.clock.now()
  if (at - registeredAt < REGISTER_EVERY) return
  registeredAt = at
  const { helper, harnessSessionId } = await bind($)
  const known = await helper.call('GET', `/v1/sessions/resolve?harness_session_id=${enc(harnessSessionId)}`)
  if (known.kind !== 'failed' || known.status !== 404) return
  const [cwd, info] = await Promise.all([$.session.cwd(), $.session.info()])
  await helper.call('POST', '/v1/sessions', {
    harness: 'claude-code',
    harness_session_id: harnessSessionId,
    transcript_path: info.transcriptPath,
    cwd,
  })
}

/**
 * Keeps the band's copy of the inbox in step with the status's `for_you`:
 * read again when the count changed or the copy grew old. Only the inbox
 * itself empties the copy: a helper of 0.12.1 counts the person's inbox,
 * which can miss what waits for this session.
 */
async function syncInbox($: EngineInterface, status: HelperStatus | null): Promise<void> {
  const count = status?.for_you ?? 0
  const held = await getInbox($)
  if (count === 0 && held.count === 0 && held.items.length === 0) return
  const fresh = (await $.clock.now()) - held.at < INBOX_MAX_AGE
  // a copy without items is still current: the questions may ask other sessions
  if (count === held.count && fresh) return
  await refreshInbox($, count)
}

/** Reads the inbox; `count` is the status's `for_you` it stands for. */
async function refreshInbox($: EngineInterface, count?: number): Promise<void> {
  const { helper } = await bind($)
  const id = (await getSnapshot($)).status?.session_id
  const reply = await helper.call<Inbox>('GET', id ? '/v1/inbox?session=' + enc(id) : '/v1/inbox')
  const at = await $.clock.now()
  if (reply.kind !== 'ok') {
    // an older helper has no inbox: nothing to show, nothing to retry soon
    await setInbox($, { items: [], count: count ?? 0, at })
    return
  }
  const items = (reply.data?.items ?? []).filter(item => item.type === 'held_turn' || (!!id && agentMayAnswer(item, id)))
  await setInbox($, { items, count: count ?? reply.data?.count ?? items.length, at })
}

/** One toast per failure or held turn, again only after it cleared. */
async function toastOnce($: EngineInterface, current: Snapshot): Promise<void> {
  const memory = current.status?.memory
  const key =
    memory?.state === 'failed'
      ? 'failed'
      : memory?.state === 'quarantined'
        ? `quarantined:${memory.quarantined_turns?.[0] ?? ''}`
        : ''
  if (key === (await getToasted($))) return
  await setToasted($, key)
  if (memory?.state === 'failed') {
    $.ui.toast(
      `Session memory upload failed: ${memory.queued ?? 0} parts queued. They upload once the server is reachable.`,
      { timeoutMs: 8000 },
    )
  } else if (memory?.state === 'quarantined') {
    const turn = memory.quarantined_turns?.[0]
    const held = (await getInbox($)).items.find(
      item => item.type === 'held_turn' && item.turn_seq === turn && item.session_id === current.status?.session_id,
    )
    const found = held?.rules?.length ? ruleNames(held.rules) : 'a possible secret'
    $.ui.toast(
      `Part ${turn ?? '?'} of this session is held for review: the server's scan found what may be ${found}. Only you see it until you release or delete it in /barcamp memory.`,
      { timeoutMs: 8000 },
    )
  }
}

/**
 * What the inbox read last holds, when it stands for the status's `for_you`:
 * the line then counts questions apart from held turns.
 */
export async function waiting($: EngineInterface): Promise<FormatOptions['waiting']> {
  const { items, count } = await getInbox($)
  if (items.length === 0 || items.length !== count) return undefined
  const questions = items.filter(item => item.type === 'question').length
  return { questions, held: items.length - questions }
}

/** The line for `/barcamp status` and surfaces without colour. */
export async function statusText($: EngineInterface): Promise<string> {
  const current = await poll($)
  return plain(statusSegments(current, await $.clock.now(), { waiting: await waiting($) }))
}

async function notice($: EngineInterface, text: string): Promise<void> {
  await updatePane($, { notice: text })
}

/** A failed call in the person's words: what failed and the helper's reason, no status code. */
function failure(what: string, reply: Reply<unknown>): string {
  if (reply.kind === 'absent') return `${what}: the helper is not running.`
  if (reply.kind === 'failed') return `${what}: ${reply.message.replace(/\.$/, '')}.`
  return ''
}

/** Refreshes everything the pane shows. */
export async function refreshPane($: EngineInterface): Promise<void> {
  const current = await getSnapshot($)
  const status = current.status
  if (status === null) return
  await refreshInbox($, status.for_you)
  await refreshSeats($, status)
  await refreshRooms($, status)
  if ((status.memory?.state ?? 'off') !== 'off') await refreshTurns($)
}

/** The room the list is narrowed to, '' for all of them. */
export async function selectedRoom($: EngineInterface, status: HelperStatus | null): Promise<string> {
  const picked = await getRoom($)
  return namedRooms(status).some(one => one.id === picked) ? picked : ''
}

/**
 * Reads the joined rooms' messages, and the open thread's. Nothing is marked
 * read: `mark_read` would also keep the messages from this session's agent.
 */
async function refreshRooms($: EngineInterface, status: HelperStatus): Promise<void> {
  const thread = await getThread($)
  const joined = namedRooms(status)
  if (joined.length === 0 && thread === null) return
  const { helper } = await bind($)
  const listed = await helper.call<Room[]>('GET', '/v1/rooms?scope=joined')
  const info = new Map((listed.kind === 'ok' ? (listed.data ?? []) : []).map(one => [one.id, one]))
  const now = await $.clock.now()
  const held = (await getPane($)).rooms
  const rooms: PaneData['rooms'] = {}
  let failed: Reply<unknown> | undefined
  await Promise.all(
    joined.map(async ({ id }) => {
      const last = info.get(id)?.last_message_at
      const unread = info.get(id)?.unread ?? 0
      const before = held[id]
      if (before && info.has(id) && before.last === last && now - before.at < ROOM_MAX_AGE) {
        rooms[id] = { ...before, unread }
        return
      }
      const reply = await helper.call<MessagePage | Message[]>(
        'GET',
        `/v1/rooms/${enc(id)}/messages?limit=${MESSAGES_SHOWN}&format=page`,
      )
      if (reply.kind !== 'ok') {
        failed = reply
        // what was read stays, and is read again at the next refresh
        rooms[id] = { messages: before?.messages ?? [], floor: before?.floor ?? 0, unread, at: 0 }
        return
      }
      // a server without the page format answers the list alone
      const page = Array.isArray(reply.data) ? { messages: reply.data } : reply.data
      const floor = page.truncated ? (page.next_before ?? 0) : 0
      rooms[id] = { messages: page.messages ?? [], floor, unread, last, at: now }
    }),
  )
  await updatePane($, { rooms })
  if (thread !== null) {
    const path = `/v1/rooms/${enc(thread.room.id)}/messages?limit=50&thread=${enc(thread.id)}`
    const reply = await helper.call<Message[]>('GET', path)
    // The helper answers newest first; a thread reads top to bottom.
    if (reply.kind === 'ok') await updatePane($, { messages: [...(reply.data ?? [])].reverse() })
    else failed = reply
  }
  if (failed) await notice($, failure('Room history', failed))
}

async function refreshSeats($: EngineInterface, status: HelperStatus): Promise<void> {
  const { helper } = await bind($)
  const seats: Seat[] = []
  let stopped = 0
  let before = ''
  while (true) {
    const page = await helper.call<Session[]>('GET', '/v1/sessions?state=busy&state=idle&state=away&limit=200' + before)
    if (page.kind !== 'ok') return updatePane($, { seats: [], stopped: 0, exchanges: [], notice: failure('Sessions', page) })
    const sessions = page.data ?? []
    for (const session of sessions) {
      // a server without the state filter lists stopped sessions too
      if (session.state === 'ended') stopped++
      else seats.push({ session, rooms: [] })
    }
    const last = sessions.at(-1)?.started_at
    if (sessions.length < 200 || !last || before === '&before=' + enc(last)) break
    before = '&before=' + enc(last)
  }
  await readHoldings(helper, seats)
  // a server without the count answers 404, and its list held every session
  const count = await helper.call<{ count: number }>('GET', '/v1/sessions/count?state=ended')
  if (count.kind === 'ok') stopped = count.data.count
  const id = status.session_id
  if (!id) return updatePane($, { seats, stopped, exchanges: [] })
  const reply = await helper.call<{items?: Exchange[]}>('GET', '/v1/sessions/' + enc(id) + '/exchanges')
  await updatePane($, { seats, stopped, exchanges: reply.kind === 'ok' ? reply.data.items ?? [] : [] })
}

/** How many sessions the pane asks what they are responsible for. */
const MAX_HOLDINGS = 30

/** Fills in what the seats' sessions are responsible for; a server without it answers 404. */
async function readHoldings(helper: Helper, seats: Seat[]): Promise<void> {
  const read = async (seat: Seat) => {
    const reply = await helper.call<Responsibility[]>('GET', `/v1/sessions/${enc(seat.session.id)}/responsibilities`)
    if (reply.kind === 'ok') seat.holds = reply.data ?? []
    return reply.kind === 'ok'
  }
  const [first, ...rest] = seats.slice(0, MAX_HOLDINGS)
  if (first && (await read(first))) await Promise.all(rest.map(read))
}

async function refreshTurns($: EngineInterface): Promise<void> {
  const { helper, harnessSessionId } = await bind($)
  const reply = await helper.call<Turn[]>('GET', `/v1/turns/${enc(harnessSessionId)}`)
  if (reply.kind !== 'ok') return notice($, failure('Memory', reply))
  await updatePane($, { turns: reply.data ?? [] })
}

/** Opens the pane, refreshed, and scrolls it to `section`; says whether it is drawn. */
export async function openPane($: EngineInterface, section?: Section, focus = false): Promise<boolean> {
  await poll($)
  await notice($, '')
  await refreshPane($)
  const opened = await $.ui.open(focus ? { id: PANE_ID, title: 'Agent Barcamp', focus } : { id: PANE_ID, title: 'Agent Barcamp' })
  if (opened.isPlaced && section !== undefined) await scrollTo($, section)
  return opened.isPlaced
}

/** Scrolls the pane to a section's head; a surface that cannot scroll leaves it be. */
export async function scrollTo($: EngineInterface, section: Section): Promise<void> {
  try {
    await $.ui.scroll({ in: PANE_ID, to: { key: `section-${section}` }, block: 'start' })
  } catch {
    // the section is still there to scroll to by hand
  }
}

/** Narrows the list to a room; picking the narrowed one again shows all. */
export async function pickRoom($: EngineInterface, id: string): Promise<void> {
  const shown = (await getThread($)) === null && (await getRoom($)) === id
  await setRoom($, shown ? '' : id)
  await setThread($, null)
  await refreshPane($)
}

/**
 * The pane shows the message's thread in place of the rooms' messages,
 * keeping the conversation read-only.
 */
export async function openThread($: EngineInterface, item: Pick<InboxItem, 'id' | 'room' | 'thread_id'>): Promise<void> {
  if (item.room === undefined) return
  await setThread($, { id: item.thread_id ?? item.id, room: item.room })
  await updatePane($, { messages: [] })
  await openPane($, 'rooms', true)
}

export async function closeThread($: EngineInterface): Promise<void> {
  await setThread($, null)
  await refreshPane($)
}

/**
 * Opens the question's thread in the person's browser; where none opens, a
 * toast gives the link. Without a link to make, the pane shows the thread.
 */
export async function openInWeb($: EngineInterface, item: InboxItem): Promise<void> {
  const server = (await getSnapshot($)).status?.server
  const url = item.room && threadURL(server, { id: item.id, room_id: item.room.id, thread_id: item.thread_id })
  if (!url) return openThread($, item)
  const { sysname } = await $.session.machine()
  try {
    // no shell: the address is one argument
    const result = await $.process.run([sysname === 'Darwin' ? 'open' : 'xdg-open', url])
    if (result.exitCode === 0) return
  } catch {
    // no opener on this machine
  }
  $.ui.toast(`Open in the web UI: ${url}`, { timeoutMs: 20000 })
}

/**
 * Puts a prompt in the prompt box that has this session's agent answer the
 * question, after what the person typed. Where no box takes it, a toast
 * gives the prompt to paste.
 */
export async function letAgentAnswer($: EngineInterface, item: InboxItem): Promise<void> {
  await fillPrompt($, agentPrompt(item), 'The prompt box holds the request for your agent. Press Enter to send it.')
}

/** Puts the start of the person's decision in the prompt box, to complete. */
export async function tellDecision($: EngineInterface, item: InboxItem): Promise<void> {
  await fillPrompt($, decisionPrompt(item), 'Complete your answer in the prompt box, then press Enter.')
}

async function fillPrompt($: EngineInterface, prompt: string, filledNote: string): Promise<void> {
  const draft = (await $.prompt.read()).text
  const filled = await $.prompt.fill(
    draft.trim() === '' ? { text: prompt, mode: 'replace' } : { text: `\n${prompt}`, mode: 'append' },
  )
  if (filled.isFilled) {
    $.ui.toast(filledNote)
    return
  }
  $.ui.toast(`Paste this prompt for your agent: ${prompt}`, { timeoutMs: 20000 })
}

/**
 * Selects the question `step` places from the selected one, for the band to
 * show and the pane's keys to act on; an answer begun in the band is left.
 */
export async function stepQuestion($: EngineInterface, step: number): Promise<void> {
  const { item } = questionAt((await getInbox($)).items, await getSelected($), step)
  await setSelected($, item?.id ?? '')
}

/**
 * Takes a question off the person's list; it stays in its room. The band
 * offers to bring it back for a while.
 */
export async function dismiss($: EngineInterface, item: InboxItem): Promise<void> {
  const { helper } = await bind($)
  const reply = await helper.call('POST', `/v1/inbox/${enc(item.id)}/dismiss`)
  if (reply.kind !== 'ok') {
    $.ui.toast(failure('Dismiss', reply), { timeoutMs: 8000 })
  } else {
    await setDismissed($, { item, until: (await $.clock.now()) + UNDO_FOR })
  }
  await refreshInbox($)
}

/** Brings a dismissed question back to the person's list. */
export async function restore($: EngineInterface, item: InboxItem): Promise<void> {
  const { helper } = await bind($)
  const reply = await helper.call('POST', `/v1/inbox/${enc(item.id)}/restore`)
  await setDismissed($, null)
  if (reply.kind === 'failed' && reply.status === 404) {
    $.ui.toast('Bringing a question back needs a newer Agent Barcamp server. It is still in its room.', { timeoutMs: 8000 })
  } else if (reply.kind !== 'ok') {
    $.ui.toast(failure('Undo', reply), { timeoutMs: 8000 })
  }
  await refreshInbox($)
}

/** A held turn as the person reads it: `part 9 of "orders migration"`. */
export function heldTurnName(item: InboxItem, mySession: string): string {
  const name = sessionFields(item.author).join(' · ')
  const of = item.session_id === mySession ? 'of this session' : name ? `of "${name}"` : 'of another session of yours'
  return `part ${item.turn_seq ?? '?'} ${of}`
}

/** Lifts the hold of the server's scan from a turn of any of the person's sessions, once they confirm. */
export async function releaseHeld($: EngineInterface, item: InboxItem): Promise<void> {
  const mine = (await getSnapshot($)).status?.session_id ?? ''
  const found = item.rules?.length ? ` The scan found what may be ${ruleNames(item.rules)} in it.` : ''
  const question = `Release ${heldTurnName(item, mine)}? Readers of its rooms can then search and read it.${found}`
  if (!(await confirm($, question, 'Release'))) return
  const { helper } = await bind($)
  const reply = await helper.call('POST', `/v1/sessions/${enc(item.session_id ?? '')}/turns/${item.turn_seq ?? 0}/release`)
  $.ui.toast(reply.kind === 'ok' ? `Released ${heldTurnName(item, mine)}.` : failure('Release', reply), { timeoutMs: 8000 })
  await refreshInbox($)
  await refreshPane($)
}

/** Deletes a held turn of any of the person's sessions, once they confirm. */
export async function deleteHeld($: EngineInterface, item: InboxItem): Promise<void> {
  const mine = (await getSnapshot($)).status?.session_id ?? ''
  if (!(await confirm($, `Delete ${heldTurnName(item, mine)} on the server?`, 'Delete'))) return
  const { helper } = await bind($)
  const reply = await helper.call('DELETE', `/v1/sessions/${enc(item.session_id ?? '')}/turns/${item.turn_seq ?? 0}`)
  $.ui.toast(reply.kind === 'ok' ? `Deleted ${heldTurnName(item, mine)}.` : failure('Delete', reply), { timeoutMs: 8000 })
  await refreshInbox($)
  await refreshPane($)
}

/** Asks a yes-or-no question; a dismissed dialog is a no. */
async function confirm($: EngineInterface, question: string, yes: string): Promise<boolean> {
  try {
    return (await $.ui.ask(question, [yes, 'Cancel'])) === yes
  } catch {
    return false
  }
}

/** Keeps a turn on this machine instead of uploading it. */
export async function holdTurn($: EngineInterface, seq: number): Promise<void> {
  const { helper, harnessSessionId } = await bind($)
  const reply = await helper.call('POST', `/v1/turns/${enc(harnessSessionId)}/${seq}/hold`)
  await notice($, reply.kind === 'ok' ? `Part ${seq} stays on this machine until you let it upload.` : failure('Keep back', reply))
  await refreshPane($)
}

/**
 * Lets a kept-back turn upload, or, once the person confirms, releases a turn
 * the server's scan held for review.
 */
export async function releaseTurn($: EngineInterface, seq: number, heldForReview = false): Promise<void> {
  if (heldForReview && !(await confirm($, `Release part ${seq} of this session? Readers of its rooms can then search and read it.`, 'Release'))) {
    return
  }
  const { helper, harnessSessionId } = await bind($)
  const reply = await helper.call('DELETE', `/v1/turns/${enc(harnessSessionId)}/${seq}/hold`)
  const done = heldForReview ? `Part ${seq} is released.` : `Part ${seq} uploads after its hold window.`
  await notice($, reply.kind === 'ok' ? done : failure('Release', reply))
  await refreshInbox($)
  await refreshPane($)
}

export async function deleteTurn($: EngineInterface, seq: number): Promise<void> {
  if (!(await confirm($, `Delete part ${seq} of this session, locally and on the server?`, 'Delete'))) {
    return
  }
  const { helper, harnessSessionId } = await bind($)
  const reply = await helper.call('DELETE', `/v1/turns/${enc(harnessSessionId)}/${seq}`)
  await notice($, reply.kind === 'ok' ? `Part ${seq} deleted.` : failure('Delete', reply))
  await refreshPane($)
}

export async function deleteSession($: EngineInterface): Promise<void> {
  if (!(await confirm($, "Delete this session's whole transcript and summary?", 'Delete all'))) return
  const { helper, harnessSessionId } = await bind($)
  const reply = await helper.call('DELETE', `/v1/sessions/${enc(harnessSessionId)}/transcript`)
  await notice($, reply.kind === 'ok' ? "This session's transcript is deleted." : failure('Delete', reply))
  await refreshPane($)
}

const SINCE: Record<string, number | 'today'> = {
  'Last 15 minutes': 15 * 60_000,
  'Last hour': 60 * 60_000,
  'Last 4 hours': 4 * 60 * 60_000,
  Today: 'today',
}

/** The start of the range a `SINCE` label names, as RFC 3339. */
function sinceTime(label: string, now: number): string | undefined {
  const span = SINCE[label]
  if (span === undefined) return undefined
  if (span === 'today') {
    const midnight = new Date(now)
    midnight.setHours(0, 0, 0, 0)
    return midnight.toISOString()
  }
  return new Date(now - span).toISOString()
}

export async function deleteSince($: EngineInterface): Promise<void> {
  let label: string
  try {
    label = await $.ui.ask('Delete the parts of this session since when?', {
      options: Object.keys(SINCE),
      header: 'Delete since',
    })
  } catch {
    return
  }
  const since = sinceTime(label, await $.clock.now())
  if (since === undefined) return notice($, `Not a range: ${label}.`)
  if (!(await confirm($, `Delete every part of this session since ${since}?`, 'Delete'))) return
  const { helper, harnessSessionId } = await bind($)
  const reply = await helper.call('DELETE', `/v1/turns/${enc(harnessSessionId)}?since=${enc(since)}`)
  await notice($, reply.kind === 'ok' ? `Parts since ${since} deleted.` : failure('Delete', reply))
  await refreshPane($)
}

export async function search($: EngineInterface, query: string): Promise<void> {
  const q = query.trim()
  await updatePane($, { query: q, hits: [] })
  if (q === '') return
  const { helper } = await bind($)
  const reply = await helper.call<SearchHit[]>('GET', `/v1/search?q=${enc(q)}`)
  if (reply.kind === 'failed' && reply.status === 404) {
    return notice($, 'Search needs a newer helper.')
  }
  if (reply.kind !== 'ok') return notice($, failure('Search', reply))
  const hits = reply.data ?? []
  await updatePane($, { hits, notice: hits.length === 0 ? 'No results.' : '' })
}

export async function setPrivate($: EngineInterface, isPrivate: boolean): Promise<string> {
  const { helper, harnessSessionId } = await bind($)
  const reply = await helper.call('POST', `/v1/sessions/${enc(harnessSessionId)}/private`, {
    private: isPrivate,
  })
  if (reply.kind !== 'ok') return failure('Private', reply)
  return isPrivate
    ? 'This session is private: nothing more of it is captured. Chat goes on.'
    : 'Session memory resumes from the next part.'
}

/**
 * `/barcamp enrol [<server URL>] [replace]`: the helper signs the workstation
 * in, to the configured server when no URL is given, and this session joins
 * its rooms once signed in.
 */
export async function enrol($: EngineInterface, server: string, replace: boolean): Promise<string> {
  const { helper } = await bind($)
  const body = { ...(server === '' ? {} : { server }), ...(replace ? { replace } : {}) }
  const reply = await helper.call<EnrolStatus>('POST', '/v1/enrol', body)
  if (reply.kind === 'failed' && reply.status === 400 && server === '') {
    return (
      'No Agent Barcamp server is configured on this machine: sign in with /barcamp enrol <server URL>. ' +
      'Whoever runs your Agent Barcamp server knows the URL.'
    )
  }
  if (reply.kind !== 'ok') return failure('Sign-in', reply)
  const st = reply.data
  const where = st.server ?? server
  if (st.state === 'failed') {
    return `Signing in to ${where} failed: ${st.error ?? 'no reason given'}. Check the server URL and try again with /barcamp enrol <server URL>.`
  }
  // the poll registers this session with the helper, which joins it once signed in
  await poll($)
  if (st.state === 'enrolled') return `Signed in to ${where}. This session joins its rooms in a moment.`
  if (st.state !== 'enrolling') return `Signing in to ${where} did not start. Try again with /barcamp enrol <server URL>.`
  const page = st.sign_in_url ? ` If no browser window opened, open ${st.sign_in_url}` : ''
  return `A browser window opened to sign in to ${where}. This session joins its rooms once you signed in.${page}`
}

export async function join($: EngineInterface, kind: string, key: string): Promise<string> {
  if ((kind !== 'repo' && kind !== 'task') || key === '') {
    return 'Usage: /barcamp join repo <group/project> | /barcamp join task <TICKET-1>'
  }
  const current = await poll($)
  if (current.reason === 'absent') return HELPER_DOWN
  const status = current.status
  const enrolment = status?.enrolment?.state
  if (enrolment === 'not_enrolled' || enrolment === 'failed') {
    return 'This workstation is not signed in to Agent Barcamp: sign in with /barcamp enrol first.'
  }
  if (!status?.session_id) return 'This session is not connected to the Agent Barcamp server yet; try again in a moment.'
  const { helper } = await bind($)
  const reply = await helper.call('POST', '/v1/rooms/join', {
    session_id: status.session_id,
    kind,
    key,
  })
  return reply.kind === 'ok' ? `Joined ${kind} room ${key}.` : failure('Join', reply)
}
