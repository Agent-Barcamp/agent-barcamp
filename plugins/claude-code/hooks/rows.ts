// What a message's row in the transcript says, as plain data: notice.tsx
// draws it. No engine calls here, so the same code runs under `node --test`.
// Every value a peer wrote goes through displayLine.

import type { MessageKind, MessageLookup, Principal, Session } from '../types'
import { displayLine, personName, scopeRef, stamp, stoppedText, subtitleOf, THEME, ticketOf } from './format.ts'
import type { RowTime } from './format.ts'

export { stamp }
export type { RowTime }

export type RowField = { label: string; text: string; attention?: true }

/** `▼` received, `▲` sent; `⚑` a question the person has to decide. */
export type Row = { mark: '▼' | '▲' | '⚑'; direction: 'received' | 'sent'; fields: RowField[] }

/** The longest subject, as the server limits it. */
const MAX_SUBJECT = 80

/** The subject, else the start of the text: older helpers post without one. */
export function subjectOf(message: { subject?: string; body?: string }): string {
  const line = message.subject || (message.body ?? '').split('\n').find(one => one.trim() !== '') || ''
  return displayLine(line, MAX_SUBJECT)
}

/**
 * Who a session is, one fact per line: handle, owner and ticket, then its
 * subtitle.
 */
export function senderLines(who: Principal): string[] {
  const ticket = ticketOf(who)
  const handle = displayLine(who.session_handle ?? '', 40)
  const first = [handle, displayLine(personName(who), 60), ticket].filter(Boolean).join(' · ')
  const subtitle = subtitleOf(who.session_name, ticket)
  return subtitle ? [first, subtitle] : [first]
}

/** A session as a principal, for the header. */
export function principalOf(session: Session): Principal {
  return {
    person: session.owner.person,
    display_name: session.owner.display_name,
    session_id: session.id,
    session_handle: session.session_handle,
    session_name: session.session_name,
    ticket: ticketOf(session),
  }
}

/** `sent 14:02 · arrived 14:31, 29 min later`; only `sent` where the arrival is unknown. */
export function whenText(sent: string, arrived: string | undefined, at: RowTime): string {
  const first = `sent ${stamp(sent, at)}`
  if (arrived === undefined || stamp(arrived, at) === '') return first
  const minutes = Math.floor((Date.parse(arrived) - Date.parse(sent)) / 60_000)
  let gap = ''
  if (minutes >= 48 * 60) gap = `, ${Math.floor(minutes / 1440)} days later`
  else if (minutes >= 60) gap = `, ${Math.floor(minutes / 60)} h later`
  else if (minutes >= 1) gap = `, ${minutes} min later`
  return `${first} · arrived ${stamp(arrived, at)}${gap}`
}

/** `#acme/api`, or `direct` for a direct message. */
function channel(message: MessageLookup): string {
  if (message.room === undefined) return ''
  return message.room.kind === 'direct' ? 'direct' : `#${displayLine(message.room.key, 80)}`
}

const joined = (...parts: string[]) => parts.filter(Boolean).join(' · ')

/** The message's scope, seen from its room's repository; '' without one. */
function scopeOf(message: MessageLookup): string {
  if (message.scope === undefined) return ''
  return scopeRef(message.scope, message.room?.kind === 'repo' ? message.room.key : '')
}

/** Why the message reached this session; its kind where the reason is unknown. */
function why(message: MessageLookup): string {
  const where = channel(message)
  switch (message.delivery?.reason) {
    case 'question':
      return joined('question to this session', where)
    case 'mention':
      return joined('mentions this session', where)
    case 'answer':
      return joined("answer to your agent's question", where)
    case 'warning':
      return where ? `! warning to everyone in ${where}` : '! warning'
    case 'direct':
      return 'direct message'
    case 'claim':
    case 'scope': {
      const claimed = message.delivery.reason === 'claim'
      const works = message.kind === 'question' ? 'works on' : 'is responsible for'
      const what = `${displayLine(message.kind, 20)} to whoever ${claimed ? 'claims' : works} ${scopeOf(message)}`
      return joined(message.kind === 'warning' ? `! ${what}` : what, where)
    }
    default:
      return joined(displayLine(message.kind, 20), where)
  }
}

/** The label lines of a list of values: the first line named, the rest under it. */
function field(label: string, ...lines: string[]): RowField[] {
  return lines.map((text, i) => ({ label: i === 0 ? label : '', text }))
}

/** What happens with a message that arrived. */
function next(message: MessageLookup): RowField[] {
  if (message.needs_decision) {
    if (!message.decision_pending) return field('Next', 'answered')
    const asker = displayLine(message.author.session_handle ?? personName(message.author), 40)
    return field('Next', `⚑ ${asker} waits for your decision`, 'tell your agent what to answer').map(one => ({
      ...one,
      attention: true,
    }))
  }
  const reason = message.delivery?.reason
  if (message.kind === 'question' && reason !== 'direct') return field('Next', 'your agent answers')
  if (message.kind === 'warning') return field('Next', 'your agent takes it into account')
  return field('Next', 'for information')
}

/** `Re` and `Subject`: for an answer, the question it answers comes first. */
function about(message: MessageLookup): RowField[] {
  const root = message.kind === 'answer' ? message.thread_root : undefined
  return [...(root ? field('Re', subjectOf(root)) : []), ...field('Subject', subjectOf(message))]
}

/** The row of a message another session sent to this one. */
export function incomingRow(message: MessageLookup, at: RowTime): Row {
  return {
    mark: message.needs_decision && message.decision_pending ? '⚑' : '▼',
    direction: 'received',
    fields: [
      ...field('From', ...senderLines(message.author)),
      ...field('Why', why(message)),
      ...field(
        'When',
        message.stopped_until
          ? stoppedText(message.created_at, message.stopped_until, at)
          : whenText(message.created_at, message.delivery?.arrived_at, at),
      ),
      ...about(message),
      ...next(message),
    ],
  }
}

const POSTED: Record<MessageKind, string> = {
  question: 'your agent asked',
  answer: 'your agent answered',
  warning: 'your agent warned',
  note: 'your agent noted',
}

/**
 * The row of the agent's own post. `peers` are the sessions it is for; with
 * none, it is for the channel.
 */
export function outgoingRow(message: MessageLookup, peers: readonly Principal[], at: RowTime): Row {
  const one = peers.length === 1 ? peers[0] : undefined
  const to = one
    ? senderLines(one)
    : [
        peers.map(who => displayLine(who.session_handle ?? personName(who), 40)).join(', ') ||
          (message.mention_handles ?? []).map(handle => displayLine(handle, 40)).join(', ') ||
          (message.scope ? `whoever is responsible for ${scopeOf(message)}` : channel(message)),
      ]
  let then = 'for information'
  if (message.kind === 'question') {
    then = message.needs_decision ? "waiting for their person's decision" : 'waiting for an answer'
  }
  return {
    mark: '▲',
    direction: 'sent',
    fields: [
      ...field('To', ...to),
      ...field('Why', joined(POSTED[message.kind] ?? 'your agent posted', channel(message))),
      ...field('When', `sent ${stamp(message.created_at, at)}`),
      ...about(message),
      ...field('Next', then),
    ],
  }
}

/** The colour of a row's title and of what the person has to do. */
export function markColor(mark: Row['mark']): string {
  if (mark === '⚑') return THEME.attention
  return mark === '▲' ? THEME.sent : THEME.brand
}

/** A web UI link's base: an http(s) origin and path, nothing that could leave it. */
const BASE = /^https?:\/\/[A-Za-z0-9.-]+(:\d+)?(\/[A-Za-z0-9._~/-]*)?$/
const ID = /^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$/

/** `path` in the web UI of `server`, made of ids only; undefined where the server or an id is off. */
function webURL(server: string | undefined, ids: readonly string[], path: string): string | undefined {
  const base = (server ?? '').replace(/\/+$/, '')
  return BASE.test(base) && ids.every(id => ID.test(id)) ? `${base}${path}` : undefined
}

/** The session's transcript in the web UI, where its parts are deleted. */
export function sessionURL(server: string | undefined, sessionId: string | undefined): string | undefined {
  const id = sessionId ?? ''
  return webURL(server, [id], `/sessions/${id}#transcript`)
}

/**
 * The message's thread in the web UI, at the message: made of the server the
 * helper is enrolled with and ids only, or undefined where either is off.
 */
export function threadURL(
  server: string | undefined,
  message: { id: string; room_id: string; thread_id?: string },
): string | undefined {
  const thread = message.thread_id || message.id
  return webURL(server, [message.id, message.room_id, thread], `/rooms/${message.room_id}?thread=${thread}#m-${message.id}`)
}
