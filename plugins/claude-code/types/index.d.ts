// The mod's state contract and the helper API shapes it reads (docs/api.md).

export type RoomKind = 'repo' | 'task' | 'direct' | 'general'

export type MessageKind = 'question' | 'answer' | 'warning' | 'note'

export type MemoryState =
  | 'pending'
  | 'uploading'
  | 'ok'
  | 'failed'
  | 'quarantined'
  | 'private'
  | 'off'

export type StatusRoom = { id: string; kind: RoomKind; key: string; online: number }

export type StatusMemory = {
  state: MemoryState
  pending_turn?: number
  upload_in_seconds?: number
  queued?: number
  last_upload?: string
  quarantined_turns?: number[]
}

export type EnrolState = 'not_enrolled' | 'enrolling' | 'enrolled' | 'failed'

/** `GET /v1/enrol`, `POST /v1/enrol` and the status's `enrolment`. */
export type EnrolStatus = {
  state: EnrolState
  server?: string
  sign_in_url?: string
  error?: string
}

/** `GET /v1/status`. */
export type HelperStatus = {
  connected: boolean
  server?: string
  session_id?: string
  rooms?: StatusRoom[]
  online?: number
  memory?: StatusMemory
  /** Absent from helpers older than `POST /v1/enrol`. */
  enrolment?: EnrolStatus
}

/** What the last poll of the helper found. */
export type Snapshot = {
  /** `ok`: status read; `absent`: no helper on the socket; `error`: it answered badly. */
  reason: 'ok' | 'absent' | 'error'
  status: HelperStatus | null
  /** When it was read, in `$.clock.now()` milliseconds. */
  at: number
}

export type Principal = { person: string; display_name?: string; session_id?: string }

export type Message = {
  id: string
  seq: number
  room_id: string
  author: Principal
  kind: MessageKind
  body: string
  created_at: string
}

export type Session = {
  id: string
  owner: Principal
  harness: string
  repo?: string
  /** Configured attributes in configured order; see docs/session-attributes.md. */
  attributes?: Attribute[]
  state: 'idle' | 'busy' | 'ended'
}

export type Attribute = {
  name: string
  label?: string
  value: string
  visibility?: 'readers' | 'owner'
}

export type Presence = { session: Session; last_seen: string }

export type TurnState = 'pending' | 'held' | 'uploading' | 'uploaded' | 'failed' | 'quarantined'

/** `GET /v1/turns/{harness_session_id}`. */
export type Turn = {
  turn_seq: number
  state: TurnState
  at: string
  upload_in_seconds?: number
  preview?: string
}

export type SearchHit = {
  type: 'message' | 'turn'
  id: string
  repo?: string
  owner: Principal
  snippet: string
  at: string
}

export type Tab = 'rooms' | 'online' | 'memory' | 'search'

/** What the pane shows; the poller fills it while the pane is open. */
export type PaneData = {
  messages: Message[]
  presence: Presence[]
  turns: Turn[]
  hits: SearchHit[]
  /** The last search, so the field keeps it. */
  query: string
  /** A line about the last action or failure, empty for none. */
  notice: string
}

declare module 'claude-code' {
  interface PluginState {
    'agent-barcamp': {
      snapshot: Shaped<Snapshot>
      tab: Tab
      room: string
      /** The kind a post from the pane goes out as. */
      postKind: MessageKind
      pane: Shaped<PaneData>
      /** The memory state the last toast was raised for, so a failure toasts once. */
      toasted: string
    }
  }
}
