// What the pane and the /barcamp command do through the helper.

import type { EngineInterface } from 'claude-code'

import type {
  EnrolStatus,
  HelperStatus,
  Message,
  MessageKind,
  Presence,
  SearchHit,
  Snapshot,
  Tab,
  Turn,
} from '../types'
import { orderedRooms, plain, statusSegments } from './format'
import { enc } from './helper'
import type { Reply } from './helper'
import {
  bind,
  getRoom,
  getSnapshot,
  getTab,
  getToasted,
  noHelper,
  setRoom,
  setSnapshot,
  setTab,
  setToasted,
  updatePane,
} from './session'

export const PANE_ID = 'barcamp'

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
  return next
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

/** Refreshes what the open tab shows. */
export async function refreshPane($: EngineInterface): Promise<void> {
  const current = await getSnapshot($)
  const status = current.status
  if (status === null) return
  switch (await getTab($)) {
    case 'rooms':
      return refreshRoom($, status)
    case 'online':
      return refreshPresence($, status)
    case 'memory':
      return refreshTurns($)
    default:
      return
  }
}

/** The room the Rooms tab shows: the one picked, else the first joined. */
export async function currentRoom($: EngineInterface, status: HelperStatus | null): Promise<string> {
  const picked = await getRoom($)
  const rooms = orderedRooms(status)
  return rooms.some(one => one.id === picked) ? picked : (rooms[0]?.id ?? '')
}

async function refreshRoom($: EngineInterface, status: HelperStatus): Promise<void> {
  const id = await currentRoom($, status)
  if (id === '') return
  const { helper } = await bind($)
  const reply = await helper.call<Message[]>('GET', `/v1/rooms/${enc(id)}/messages?limit=50`)
  if (reply.kind !== 'ok') return notice($, failure('Room history', reply))
  // The helper answers newest first; the pane reads top to bottom.
  const messages = [...(reply.data ?? [])].reverse()
  await updatePane($, { messages })
}

async function refreshPresence($: EngineInterface, status: HelperStatus): Promise<void> {
  const { helper } = await bind($)
  const bySession = new Map<string, Presence>()
  for (const one of status.rooms ?? []) {
    const reply = await helper.call<Presence[]>('GET', `/v1/rooms/${enc(one.id)}/presence`)
    if (reply.kind !== 'ok') return notice($, failure('Presence', reply))
    for (const presence of reply.data ?? []) bySession.set(presence.session.id, presence)
  }
  await updatePane($, { presence: [...bySession.values()] })
}

async function refreshTurns($: EngineInterface): Promise<void> {
  const { helper, harnessSessionId } = await bind($)
  const reply = await helper.call<Turn[]>('GET', `/v1/turns/${enc(harnessSessionId)}`)
  if (reply.kind !== 'ok') return notice($, failure('Turns', reply))
  await updatePane($, { turns: reply.data ?? [] })
}

export async function switchTab($: EngineInterface, next: Tab): Promise<void> {
  await setTab($, next)
  await notice($, '')
  await refreshPane($)
}

export async function pickRoom($: EngineInterface, id: string): Promise<void> {
  await setRoom($, id)
  await refreshPane($)
}

/** Posts into the room shown, as the person (no session id). */
export async function post($: EngineInterface, kind: MessageKind, body: string): Promise<void> {
  const text = body.trim()
  if (text === '') return
  const id = await currentRoom($, (await getSnapshot($)).status)
  if (id === '') return notice($, 'Join a room first.')
  const { helper } = await bind($)
  const reply = await helper.call<Message>('POST', '/v1/messages', { room_id: id, kind, body: text })
  await notice($, reply.kind === 'ok' ? '' : failure('Post', reply))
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
