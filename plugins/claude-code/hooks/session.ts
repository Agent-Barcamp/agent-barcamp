// The session's state and its binding to the helper. Only this file reads and
// writes `$.state`: validate lists a module's values from the atoms each file
// declares itself.

import { atom, read, update } from 'claude-code'
import type { EngineInterface, StateDollar } from 'claude-code'

import type { DismissedItem, InboxState, PaneData, Snapshot, ThreadView } from '../types'
import { helper, socketPath } from './helper'
import type { Helper } from './helper'

export function noHelper(): Snapshot {
  return { reason: 'absent', status: null, at: 0 }
}

function emptyPane(): PaneData {
  return { messages: [], scopes: [], feed: null, seats: [], stopped: 0, exchanges: [], conversation: '', turns: [], allParts: false, hits: [], query: '', notice: '' }
}

export function emptyInbox(): InboxState {
  return { items: [], count: 0, at: 0 }
}

// Bump a shape tag when that value's fields change: a reload keeps what the
// previous code stored, and the tag declines it.
const snapshot = atom({ plugin: 'agent-barcamp', key: 'snapshot' } as const, noHelper(), {
  shape: 'snapshot-2',
})
const scope = atom({ plugin: 'agent-barcamp', key: 'scope' } as const, '')
const thread = atom({ plugin: 'agent-barcamp', key: 'thread' } as const, null as ThreadView | null, {
  shape: 'thread-3',
})
const inbox = atom({ plugin: 'agent-barcamp', key: 'inbox' } as const, emptyInbox(), { shape: 'inbox-4' })
/** The question the band shows and the pane's keys act on; '' is the newest. */
const selected = atom({ plugin: 'agent-barcamp', key: 'selected' } as const, '')
const pane = atom({ plugin: 'agent-barcamp', key: 'pane' } as const, emptyPane(), {
  shape: 'pane-7',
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
export function getSelected($: StateDollar): Promise<string> {
  return read($, selected)
}
export async function setSelected($: StateDollar, value: string): Promise<void> {
  await update($, selected, () => value)
}
export function getScope($: StateDollar): Promise<string> {
  return read($, scope)
}
export async function setScope($: StateDollar, value: string): Promise<void> {
  await update($, scope, () => value)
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

let client: Promise<Helper> | undefined

/**
 * The helper client for this session's socket, worked out once per module
 * load, and the harness session id the helper knows the session by, read at
 * each call: /resume and /clear change it under a loaded module.
 */
export async function bind($: EngineInterface): Promise<Binding> {
  client ??= socketPath($).then(socket => helper($, socket))
  const [known, harnessSessionId] = await Promise.all([client, $.session.id()])
  return { helper: known, harnessSessionId }
}
