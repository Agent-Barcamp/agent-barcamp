// The status line and other text of the mod, as plain data. No engine calls here, so the same code runs
// under `node --test` against plugins/testdata/statusline.json, the cases the
// helper's own renderer (Codex, the classic statusLine) must match too.

import type { Attribute, HelperStatus, Snapshot, StatusMemory, StatusRoom } from '../types'

export type Color = 'green' | 'red' | 'yellow' | 'gray'

/** One run of text of the line; `color` absent draws in the default colour. */
export type Segment = { text: string; color?: Color; dim?: boolean }

export type FormatOptions = {
  /** IANA zone for the `✓ 14:02` time; the host's zone when left out. */
  timeZone?: string
}

/** `100` → `1:40`. */
export function countdown(seconds: number): string {
  const total = Math.max(0, Math.round(seconds))
  const minutes = Math.floor(total / 60)
  const rest = total % 60
  return `${minutes}:${rest < 10 ? '0' : ''}${rest}`
}

/** `2026-12-10T14:02:00Z` → `14:02` in `timeZone`. */
export function clockTime(iso: string, timeZone?: string): string {
  const at = new Date(iso)
  if (Number.isNaN(at.getTime())) return ''
  return new Intl.DateTimeFormat('en-GB', {
    hour: '2-digit',
    minute: '2-digit',
    hourCycle: 'h23',
    timeZone,
  }).format(at)
}

/**
 * The memory part of the line. `elapsedSeconds` counts down a pending turn
 * between two reads of the helper.
 */
export function memorySegment(
  memory: StatusMemory | undefined,
  options: FormatOptions & { elapsedSeconds?: number } = {},
): Segment {
  switch (memory?.state) {
    case 'pending': {
      const left = (memory.upload_in_seconds ?? 0) - (options.elapsedSeconds ?? 0)
      return { text: `↑ turn ${memory.pending_turn ?? '?'} in ${countdown(left)}` }
    }
    case 'uploading':
      return { text: '↑ uploading' }
    case 'ok': {
      const time = memory.last_upload ? clockTime(memory.last_upload, options.timeZone) : ''
      return { text: time ? `✓ ${time}` : '✓', color: 'green' }
    }
    case 'failed':
      return { text: `⚠ ${memory.queued ?? 0} queued`, color: 'red' }
    case 'quarantined':
      return {
        text: `⚠ review turn ${memory.quarantined_turns?.[0] ?? '?'}`,
        color: 'yellow',
      }
    case 'private':
      return { text: '○ private', dim: true }
    default:
      return { text: 'off', dim: true }
  }
}

/** A session's attributes as `Label: value · …`, in their configured order. */
export function attributeText(attributes: readonly Attribute[] | undefined): string {
  return (attributes ?? []).map(a => `${a.label || a.name}: ${a.value}`).join(' · ')
}

/** The joined rooms in the helper's order, which follows the configured rooms. */
export function joinedRooms(status: HelperStatus | null): StatusRoom[] {
  return status?.rooms ?? []
}

/**
 * The whole line: `barcamp ● acme/api · PROJ-319 · general   4 online   memory ✓ 14:02`.
 * `now` is when it is drawn, in milliseconds, to count a pending turn down.
 */
export function statusSegments(
  snapshot: Snapshot,
  now: number,
  options: FormatOptions = {},
): Segment[] {
  const head: Segment = { text: 'barcamp ' }
  if (snapshot.reason === 'absent' || snapshot.status === null) {
    const why = snapshot.reason === 'absent' ? 'helper not running' : 'helper not answering'
    return [head, { text: '○', color: 'gray' }, { text: ` ${why}`, dim: true }]
  }
  const status = snapshot.status
  const enrolment = status.enrolment?.state
  if (enrolment === 'not_enrolled' || enrolment === 'failed' || enrolment === 'enrolling') {
    const why = enrolment === 'enrolling' ? 'signing in' : 'not signed in'
    return [head, { text: '○', color: 'gray' }, { text: ` ${why}`, dim: true }]
  }
  const elapsedSeconds = Math.max(0, (now - snapshot.at) / 1000)
  const memory = memorySegment(status.memory, { ...options, elapsedSeconds })
  const memoryPart: Segment[] = [{ text: '   memory ' }, memory]
  if (!status.connected) {
    return [head, { text: '○', color: 'red' }, { text: ' disconnected', color: 'red' }, ...memoryPart]
  }
  const keys = joinedRooms(status).map(room => room.key)
  return [
    head,
    { text: '●', color: 'green' },
    { text: ` ${keys.length > 0 ? keys.join(' · ') : 'no rooms'}` },
    { text: `   ${status.online ?? 0} online` },
    ...memoryPart,
  ]
}

/** The line as plain text. */
export function plain(segments: readonly Segment[]): string {
  return segments.map(segment => segment.text).join('')
}
