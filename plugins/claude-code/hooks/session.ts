// The session's state and its binding to the helper. Only this file reads and
// writes `$.state`: validate lists a module's values from the atoms each file
// declares itself.

import { atom, read, update } from 'claude-code'
import type { EngineInterface, StateDollar } from 'claude-code'

import type { MessageKind, PaneData, Snapshot, Tab } from '../types'
import { helper, socketPath } from './helper'
import type { Helper } from './helper'

export function noHelper(): Snapshot {
  return { reason: 'absent', status: null, at: 0 }
}

function emptyPane(): PaneData {
  return { messages: [], presence: [], turns: [], hits: [], query: '', notice: '' }
}

// Bump a shape tag when that value's fields change: a reload keeps what the
// previous code stored, and the tag declines it.
const snapshot = atom({ plugin: 'agent-barcamp', key: 'snapshot' } as const, noHelper(), {
  shape: 'snapshot-1',
})
const tab = atom({ plugin: 'agent-barcamp', key: 'tab' } as const, 'rooms')
const room = atom({ plugin: 'agent-barcamp', key: 'room' } as const, '')
const postKind = atom({ plugin: 'agent-barcamp', key: 'postKind' } as const, 'note')
const pane = atom({ plugin: 'agent-barcamp', key: 'pane' } as const, emptyPane(), {
  shape: 'pane-1',
})
const toasted = atom({ plugin: 'agent-barcamp', key: 'toasted' } as const, '')

// Reads subscribe a drawing that makes them; writes redraw those readers.
export function getSnapshot($: StateDollar): Promise<Snapshot> {
  return read($, snapshot)
}
export async function setSnapshot($: StateDollar, value: Snapshot): Promise<void> {
  await update($, snapshot, () => value)
}
export function getTab($: StateDollar): Promise<Tab> {
  return read($, tab)
}
export async function setTab($: StateDollar, value: Tab): Promise<void> {
  await update($, tab, () => value)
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
