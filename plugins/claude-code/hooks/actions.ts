// What the pane, the band and the /barcamp command do through the helper.

import type { EngineInterface } from 'claude-code'

import type {
  ActivityItem,
  EnrolStatus,
  HelperStatus,
  Inbox,
  InboxItem,
  Message,
  MessageKind,
  Presence,
  SearchHit,
  Seat,
  Section,
  Snapshot,
  Turn,
} from '../types'
import { agentPrompt, joinedRooms, personName, plain, roomNames, statusSegments } from './format'
import { enc } from './helper'
import type { Reply } from './helper'
import {
  bind,
  emptyInbox,
  getInbox,
  getRoom,
  getSnapshot,
  getThread,
  getToasted,
  noHelper,
  setAnswering,
  setInbox,
  setRoom,
  setSnapshot,
  setThread,
  setToasted,
  updatePane,
} from './session'

export const PANE_ID = 'barcamp'

/** Milliseconds after which the band reads the inbox again although its size stayed. */
const INBOX_MAX_AGE = 30_000

/** How many entries "Just happened" shows. */
const ACTIVITY_SHOWN = 5

/** One poll of `GET /v1/status`; returns the snapshot it stored. */
export async function poll($: EngineInterface): Promise<Snapshot> {
  const { helper, harnessSessionId } = await bind($)
  const reply = await helper.call<HelperStatus>(
    'GET',
    `/v1/status?harness_session_id=${enc(harnessSessionId)}`,
  )
  const at = await $.clock.now()
  const next: Snapshot =
    reply.kind === 'ok'
      ? { reason: 'ok', status: reply.data, at }
      : reply.kind === 'absent'
        ? noHelper()
        : { reason: 'error', status: null, at }
  const previous = await getSnapshot($)
  // An unchanged absence draws nothing new; a status is stored each time so
  // the countdown restarts from the helper's figure.
  if (next.reason === 'ok' || next.reason !== previous.reason) {
    await setSnapshot($, next)
  }
  await toastOnce($, next)
  await syncInbox($, next.status)
  return next
}

/**
 * Keeps the band's copy of the inbox in step with the status's `for_you`:
 * read again when the count changed or the copy grew old, emptied at zero.
 */
async function syncInbox($: EngineInterface, status: HelperStatus | null): Promise<void> {
  const count = status?.for_you ?? 0
  const held = await getInbox($)
  if (count === 0) {
    if (held.count !== 0 || held.items.length > 0) await setInbox($, emptyInbox())
    return
  }
  const fresh = (await $.clock.now()) - held.at < INBOX_MAX_AGE
  if (count === held.count && held.items.length > 0 && fresh) return
  await refreshInbox($, count)
}

/** Reads the inbox; `count` is the status's `for_you` it stands for. */
async function refreshInbox($: EngineInterface, count?: number): Promise<void> {
  const { helper } = await bind($)
  const reply = await helper.call<Inbox>('GET', '/v1/inbox')
  const at = await $.clock.now()
  if (reply.kind !== 'ok') {
    // an older helper has no inbox: nothing to show, nothing to retry soon
    await setInbox($, { items: [], count: count ?? 0, at })
    return
  }
  const items = reply.data?.items ?? []
  await setInbox($, { items, count: count ?? reply.data?.count ?? items.length, at })
}

/** One toast per failure or quarantine, again only after it cleared. */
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
      `Session memory upload failed: ${memory.queued ?? 0} turns queued. They upload once the server is reachable.`,
      { timeoutMs: 8000 },
    )
  } else if (memory?.state === 'quarantined') {
    $.ui.toast(
      `The server quarantined turn ${memory.quarantined_turns?.[0] ?? '?'} for a possible secret. Review it in /barcamp memory.`,
      { timeoutMs: 8000 },
    )
  }
}

/** The line for `/barcamp status` and surfaces without colour. */
export async function statusText($: EngineInterface): Promise<string> {
  const current = await poll($)
  return plain(statusSegments(current, await $.clock.now()))
}

async function notice($: EngineInterface, text: string): Promise<void> {
  await updatePane($, { notice: text })
}

function failure(what: string, reply: Reply<unknown>): string {
  if (reply.kind === 'absent') return `${what}: the helper is not running.`
  if (reply.kind === 'failed') return `${what}: ${reply.message} (${reply.status}).`
  return ''
}

/** Refreshes everything the pane shows. */
export async function refreshPane($: EngineInterface): Promise<void> {
  const current = await getSnapshot($)
  const status = current.status
  if (status === null) return
  await refreshInbox($, status.for_you)
  await refreshSeats($, status)
  await refreshActivity($)
  await refreshRoom($, status)
  if ((status.memory?.state ?? 'off') !== 'off') await refreshTurns($)
}

/** The room the Rooms section shows: the one picked, else the first joined. */
export async function currentRoom($: EngineInterface, status: HelperStatus | null): Promise<string> {
  const picked = await getRoom($)
  const rooms = joinedRooms(status)
  return rooms.some(one => one.id === picked) ? picked : (rooms[0]?.id ?? '')
}

async function refreshRoom($: EngineInterface, status: HelperStatus): Promise<void> {
  const thread = await getThread($)
  const id = thread?.room.id ?? (await currentRoom($, status))
  if (id === '') return
  const { helper } = await bind($)
  const only = thread ? `&thread=${enc(thread.id)}` : ''
  const reply = await helper.call<Message[]>('GET', `/v1/rooms/${enc(id)}/messages?limit=50${only}`)
  if (reply.kind !== 'ok') return notice($, failure('Room history', reply))
  // The helper answers newest first; the pane reads top to bottom.
  const messages = [...(reply.data ?? [])].reverse()
  await updatePane($, { messages })
}

/** Who is around the fire: every session in the joined rooms, with the rooms it sits in. */
async function refreshSeats($: EngineInterface, status: HelperStatus): Promise<void> {
  const { helper } = await bind($)
  const rooms = joinedRooms(status)
  const names = roomNames(rooms)
  const bySession = new Map<string, Seat>()
  for (const [i, one] of rooms.entries()) {
    const reply = await helper.call<Presence[]>('GET', `/v1/rooms/${enc(one.id)}/presence`)
    if (reply.kind !== 'ok') return notice($, failure('Presence', reply))
    for (const { session } of reply.data ?? []) {
      const seat = bySession.get(session.id) ?? { session, rooms: [] }
      seat.rooms.push(`#${names[i] ?? one.key}`)
      bySession.set(session.id, seat)
    }
  }
  await updatePane($, { seats: [...bySession.values()] })
}

/** What just happened in the person's rooms; nothing from a helper or server without it. */
async function refreshActivity($: EngineInterface): Promise<void> {
  const { helper } = await bind($)
  const reply = await helper.call<{ items?: ActivityItem[] } | ActivityItem[]>(
    'GET',
    `/v1/activity?limit=${ACTIVITY_SHOWN}`,
  )
  if (reply.kind !== 'ok') return updatePane($, { activity: [] })
  const items = Array.isArray(reply.data) ? reply.data : (reply.data?.items ?? [])
  await updatePane($, { activity: items.slice(0, ACTIVITY_SHOWN) })
}

async function refreshTurns($: EngineInterface): Promise<void> {
  const { helper, harnessSessionId } = await bind($)
  const reply = await helper.call<Turn[]>('GET', `/v1/turns/${enc(harnessSessionId)}`)
  if (reply.kind !== 'ok') return notice($, failure('Turns', reply))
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

/**
 * Moves a site's focus ring onto one of the mod's elements; a site without
 * the keys refuses, and the element is still there to click.
 */
export async function focus($: EngineInterface, requestId: string, key: string): Promise<void> {
  try {
    await $.ui.focus({ requestId, key })
  } catch {
    // as refused
  }
}

export async function pickRoom($: EngineInterface, id: string): Promise<void> {
  await setRoom($, id)
  await setThread($, null)
  await refreshPane($)
}

/** The pane shows the question's thread in place of its room's conversation. */
export async function openThread($: EngineInterface, item: InboxItem): Promise<void> {
  if (item.room === undefined) return
  await setThread($, { id: item.thread_id ?? item.id, room: item.room })
  await openPane($, 'rooms', true)
}

export async function closeThread($: EngineInterface): Promise<void> {
  await setThread($, null)
  await refreshPane($)
}

/** Posts into the room or thread shown, as the person (no session id). */
export async function post($: EngineInterface, kind: MessageKind, body: string): Promise<void> {
  const text = body.trim()
  if (text === '') return
  const thread = await getThread($)
  const id = thread?.room.id ?? (await currentRoom($, (await getSnapshot($)).status))
  if (id === '') return notice($, 'Join a room first.')
  const { helper } = await bind($)
  const reply = await helper.call<Message>(
    'POST',
    '/v1/messages',
    thread ? { room_id: id, kind, body: text, thread_id: thread.id } : { room_id: id, kind, body: text },
  )
  await notice($, reply.kind === 'ok' ? '' : failure('Post', reply))
  await refreshPane($)
}

/** Answers a question for the person, as the person, in its thread. */
export async function answer($: EngineInterface, item: InboxItem, body: string): Promise<void> {
  const text = body.trim()
  if (text === '' || item.room === undefined) return
  const { helper } = await bind($)
  const reply = await helper.call<Message>('POST', '/v1/messages', {
    room_id: item.room.id,
    kind: 'answer',
    body: text,
    thread_id: item.thread_id ?? item.id,
  })
  if (reply.kind !== 'ok') {
    $.ui.toast(failure('Answer', reply), { timeoutMs: 8000 })
    return
  }
  await setAnswering($, '')
  $.ui.toast(`Answer sent to ${personName(item.author)}.`)
  await refreshInbox($)
}

/**
 * Puts a prompt in the prompt box that has this session's agent answer the
 * question, after what the person typed. Where no box takes it, a toast
 * gives the prompt to paste.
 */
export async function letAgentAnswer($: EngineInterface, item: InboxItem): Promise<void> {
  const prompt = agentPrompt(item)
  const draft = (await $.prompt.read()).text
  const filled = await $.prompt.fill(
    draft.trim() === '' ? { text: prompt, mode: 'replace' } : { text: `\n${prompt}`, mode: 'append' },
  )
  if (filled.isFilled) {
    $.ui.toast('The prompt box holds the request for your agent. Press Enter to send it.')
    return
  }
  $.ui.toast(`Paste this prompt for your agent: ${prompt}`, { timeoutMs: 20000 })
}

/** "Later": the item leaves the inbox. */
export async function dismiss($: EngineInterface, item: InboxItem): Promise<void> {
  const { helper } = await bind($)
  const reply = await helper.call('POST', `/v1/inbox/${enc(item.id)}/dismiss`)
  if (reply.kind !== 'ok') $.ui.toast(failure('Later', reply), { timeoutMs: 8000 })
  await setAnswering($, '')
  await refreshInbox($)
}

/** Asks a yes-or-no question; a dismissed dialog is a no. */
async function confirm($: EngineInterface, question: string, yes: string): Promise<boolean> {
  try {
    return (await $.ui.ask(question, [yes, 'Cancel'])) === yes
  } catch {
    return false
  }
}

export async function holdTurn($: EngineInterface, seq: number): Promise<void> {
  const { helper, harnessSessionId } = await bind($)
  const reply = await helper.call('POST', `/v1/turns/${enc(harnessSessionId)}/${seq}/hold`)
  await notice($, reply.kind === 'ok' ? `Turn ${seq} is held until you release it.` : failure('Hold', reply))
  await refreshPane($)
}

export async function releaseTurn($: EngineInterface, seq: number): Promise<void> {
  const { helper, harnessSessionId } = await bind($)
  const reply = await helper.call('DELETE', `/v1/turns/${enc(harnessSessionId)}/${seq}/hold`)
  await notice($, reply.kind === 'ok' ? `Turn ${seq} uploads after its hold window.` : failure('Release', reply))
  await refreshPane($)
}

export async function deleteTurn($: EngineInterface, seq: number): Promise<void> {
  if (!(await confirm($, `Delete turn ${seq} of this session, locally and on the server?`, 'Delete'))) {
    return
  }
  const { helper, harnessSessionId } = await bind($)
  const reply = await helper.call('DELETE', `/v1/turns/${enc(harnessSessionId)}/${seq}`)
  await notice($, reply.kind === 'ok' ? `Turn ${seq} deleted.` : failure('Delete', reply))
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
    label = await $.ui.ask('Delete the turns of this session since when?', {
      options: Object.keys(SINCE),
      header: 'Delete since',
    })
  } catch {
    return
  }
  const since = sinceTime(label, await $.clock.now())
  if (since === undefined) return notice($, `Not a range: ${label}.`)
  if (!(await confirm($, `Delete every turn of this session since ${since}?`, 'Delete'))) return
  const { helper, harnessSessionId } = await bind($)
  const reply = await helper.call('DELETE', `/v1/turns/${enc(harnessSessionId)}?since=${enc(since)}`)
  await notice($, reply.kind === 'ok' ? `Turns since ${since} deleted.` : failure('Delete', reply))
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
    : 'Session memory resumes from the next turn.'
}

/** `/barcamp enrol <server URL> [replace]`: the helper signs the workstation in. */
export async function enrol($: EngineInterface, server: string, replace: boolean): Promise<string> {
  if (server === '') return 'Usage: /barcamp enrol <server URL> [replace]'
  const { helper } = await bind($)
  const reply = await helper.call<EnrolStatus>('POST', '/v1/enrol', replace ? { server, replace } : { server })
  if (reply.kind !== 'ok') return failure('Sign-in', reply)
  const st = reply.data
  await poll($)
  if (st.state !== 'enrolling') return `Already signed in to ${st.server ?? server}.`
  const page = st.sign_in_url ? ` If no browser window opened, open ${st.sign_in_url}` : ''
  return `A browser window opened to sign in to ${st.server ?? server}. Sessions join their rooms once you signed in.${page}`
}

export async function join($: EngineInterface, kind: string, key: string): Promise<string> {
  if ((kind !== 'repo' && kind !== 'task') || key === '') {
    return 'Usage: /barcamp join repo <group/project> | /barcamp join task <TICKET-1>'
  }
  const status = (await poll($)).status
  if (!status?.session_id) return 'Not registered with the server yet.'
  const { helper } = await bind($)
  const reply = await helper.call('POST', '/v1/rooms/join', {
    session_id: status.session_id,
    kind,
    key,
  })
  return reply.kind === 'ok' ? `Joined ${kind} room ${key}.` : failure('Join', reply)
}
