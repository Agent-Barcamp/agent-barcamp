// The session's state and its binding to the helper. Only this file reads and
// writes `$.state`: validate lists a module's values from the atoms each file
// declares itself.

import { atom, read, update } from 'claude-code'
import type { EngineInterface, StateDollar } from 'claude-code'

import type { DismissedItem, InboxState, MessageKind, PaneData, Snapshot, ThreadView } from '../types'
import { helper, socketPath } from './helper'
import type { Helper } from './helper'

export function noHelper(): Snapshot {
  return { reason: 'absent', status: null, at: 0 }
}

function emptyPane(): PaneData {
  return { messages: [], seats: [], activity: [], turns: [], hits: [], query: '', notice: '' }
}

export function emptyInbox(): InboxState {
  return { items: [], count: 0, at: 0 }
}

// Bump a shape tag when that value's fields change: a reload keeps what the
// previous code stored, and the tag declines it.
const snapshot = atom({ plugin: 'agent-barcamp', key: 'snapshot' } as const, noHelper(), {
  shape: 'snapshot-2',
})
const room = atom({ plugin: 'agent-barcamp', key: 'room' } as const, '')
const thread = atom({ plugin: 'agent-barcamp', key: 'thread' } as const, null as ThreadView | null, {
  shape: 'thread-2',
})
const inbox = atom({ plugin: 'agent-barcamp', key: 'inbox' } as const, emptyInbox(), { shape: 'inbox-2' })
const answering = atom({ plugin: 'agent-barcamp', key: 'answering' } as const, '')
/** The question the band shows and the pane's keys act on; '' is the newest. */
const selected = atom({ plugin: 'agent-barcamp', key: 'selected' } as const, '')
const postKind = atom({ plugin: 'agent-barcamp', key: 'postKind' } as const, 'note')
const pane = atom({ plugin: 'agent-barcamp', key: 'pane' } as const, emptyPane(), {
  shape: 'pane-2',
})
const toasted = atom({ plugin: 'agent-barcamp', key: 'toasted' } as const, '')
const dismissed = atom({ plugin: 'agent-barcamp', key: 'dismissed' } as const, null as DismissedItem | null, {
  shape: 'dismissed-1',
})

// Reads subscribe a drawing that makes them; writes redraw those readers.
export function getSnapshot($: StateDollar): Promise<Snapshot> {
  return read($, snapshot)
}
export async function setSnapshot($: StateDollar, value: Snapshot): Promise<void> {
  await update($, snapshot, () => value)
}
export function getThread($: StateDollar): Promise<ThreadView | null> {
  return read($, thread)
}
export async function setThread($: StateDollar, value: ThreadView | null): Promise<void> {
  await update($, thread, () => value)
}
export function getInbox($: StateDollar): Promise<InboxState> {
  return read($, inbox)
}
export async function setInbox($: StateDollar, value: InboxState): Promise<void> {
  await update($, inbox, () => value)
}
export function getAnswering($: StateDollar): Promise<string> {
  return read($, answering)
}
export async function setAnswering($: StateDollar, value: string): Promise<void> {
  await update($, answering, () => value)
}
export function getSelected($: StateDollar): Promise<string> {
  return read($, selected)
}
export async function setSelected($: StateDollar, value: string): Promise<void> {
  await update($, selected, () => value)
}
export function getRoom($: StateDollar): Promise<string> {
  return read($, room)
}
export async function setRoom($: StateDollar, value: string): Promise<void> {
  await update($, room, () => value)
}
export function getPostKind($: StateDollar): Promise<MessageKind> {
  return read($, postKind)
}
export async function setPostKind($: StateDollar, value: MessageKind): Promise<void> {
  await update($, postKind, () => value)
}
export function getPane($: StateDollar): Promise<PaneData> {
  return read($, pane)
}
export async function updatePane($: StateDollar, change: Partial<PaneData>): Promise<void> {
  await update($, pane, data => ({ ...data, ...change }))
}
export function getToasted($: StateDollar): Promise<string> {
  return read($, toasted)
}
export async function setToasted($: StateDollar, value: string): Promise<void> {
  await update($, toasted, () => value)
}

export function getDismissed($: StateDollar): Promise<DismissedItem | null> {
  return read($, dismissed)
}
export async function setDismissed($: StateDollar, value: DismissedItem | null): Promise<void> {
  await update($, dismissed, () => value)
}

export type Binding = { helper: Helper; harnessSessionId: string }

let binding: Promise<Binding> | undefined

/**
 * The helper client for this session's socket and the harness session id the
 * helper knows the session by. Worked out once per module load.
 */
export function bind($: EngineInterface): Promise<Binding> {
  binding ??= (async () => {
    const [socket, harnessSessionId] = await Promise.all([socketPath($), $.session.id()])
    return { helper: helper($, socket), harnessSessionId }
  })()
  return binding
}
