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
  session_handle?: string
  /** The session's ticket key; absent without one and from older helpers. */
  session_ticket?: string
  /** How long a `/rename` may be, while sessions show what they work on; absent from older helpers. */
  subtitle_limit?: number
  talking?: number
  waiting?: number
  /** Questions to this session that need the person's decision. */
  decisions?: number
  connected: boolean
  server?: string
  session_id?: string
  rooms?: StatusRoom[]
  online?: number
  memory?: StatusMemory
  /** Absent from helpers older than `POST /v1/enrol`. */
  enrolment?: EnrolStatus
  /** What waits for the person (`GET /v1/inbox`); absent from older helpers. */
  for_you?: number
  /** The held turns among `for_you`; absent from older helpers. */
  held_turns?: number
  /** What the person switched off; absent from older helpers. */
  opt_out?: OptOut
}

/**
 * What the person switched off, on this workstation or for their account:
 * Agent Barcamp as a whole (`off`), or memory for every new session.
 */
export type OptOut = { off?: boolean; memory_off?: boolean }

/** What the last poll of the helper found. */
export type Snapshot = {
  /** `ok`: status read; `absent`: no helper on the socket; `error`: it answered badly. */
  reason: 'ok' | 'absent' | 'error'
  status: HelperStatus | null
  /** When it was read, in `$.clock.now()` milliseconds. */
  at: number
  /**
   * Whether the helper was connected at any poll since this session's mod
   * loaded: until it was, a disconnected status is a first connection, not a
   * failure. Absent (other renderers) reads as a failure.
   */
  connectedOnce?: boolean
  /** What the person switched off: the helper's, or the workstation settings' while no helper runs. */
  opt_out?: OptOut
}

export type Principal = {
  person: string
  display_name?: string
  session_id?: string
  /** What the session works on, else its branch, else a short id; absent from older servers. */
  session_handle?: string
  session_name?: string
  /** The session's ticket key; absent without one, when only its owner may see it, and from older servers. */
  ticket?: string
}

export type Exchange = Message & { room: InboxRoom; peer_id?: string; peer_handle?: string; waiting?: boolean }

export type Message = {
  id: string
  seq: number
  room_id: string
  mention_handles?: string[]
  author: Principal
  kind: MessageKind
  body: string
  /** The author's one line for people; absent from older helpers and servers. */
  subject?: string
  /** A question the asked session's person has to decide. */
  needs_decision?: boolean
  mentions?: string[]
  thread_id?: string
  /** What the message is about, if its author said. */
  scope?: Scope
  created_at: string
}

/** `GET /v1/rooms`: what the pane reads of a listed room. */
export type Room = { id: string; unread?: number; last_message_at?: string }

/**
 * `GET /v1/rooms/{id}/messages?format=page`, newest first; `truncated` when
 * older ones did not fit, `next_before` then the oldest seq that did.
 */
export type MessagePage = { messages: Message[]; truncated?: boolean; next_before?: number }

/** A joined room's newest messages as last read. */
export type RoomFeed = {
  messages: Message[]
  /** Below this seq older messages did not fit the answer; 0 when all did. */
  floor: number
  unread: number
  /** The room's `last_message_at` when they were read. */
  last?: string
  /** When they were read, in `$.clock.now()` milliseconds. */
  at: number
}

/** What a responsibility or a message is about (api.Scope). */
export type Scope = { kind: string; repo?: string; key: string }

/** `GET /v1/sessions/{id}/responsibilities`: what a session holds. */
export type Responsibility = { kind: 'claims' | 'working_on' | 'reviewing' | 'waiting_on'; scope: Scope }

/**
 * `GET /v1/messages/{id}`: a message with its room and, for a reply, the
 * message its thread answers.
 */
export type MessageLookup = Message & {
  room?: InboxRoom
  thread_root?: Message
  /** For a question that needs a decision: no asked session answered yet. */
  decision_pending?: boolean
  /** As `InboxItem.stopped_until`, for this session. */
  stopped_until?: string
  /** How the helper delivered it into this session; absent where it did not. */
  delivery?: { reason?: DeliveryReason; arrived_at: string }
}

/** Why a message was delivered; a newer server may send others. */
export type DeliveryReason = 'question' | 'mention' | 'answer' | 'warning' | 'direct' | 'claim' | 'scope'

export type Session = {
  started_at?: string
  id: string
  owner: Principal
  harness: string
  repo?: string
  /** Configured attributes in configured order; see docs/session-attributes.md. */
  attributes?: Attribute[]
  /** `away`: not heard from lately; `ended` reads as stopped. */
  state: 'idle' | 'busy' | 'away' | 'ended'
  /** When an `away` session was last heard from. */
  away_since?: string
  /** As `Principal.session_name`. */
  session_handle?: string
  session_name?: string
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

export type InboxRoom = { id: string; kind: RoomKind; key: string }

/**
 * Why an inbox item waits for the person: a question asks them (`asked_you`),
 * asked one of their sessions and found no answer in ten minutes
 * (`unanswered`), or a turn is held for review (`held`). Absent from older
 * servers.
 */
export type InboxReason = 'asked_you' | 'unanswered' | 'asked_session' | 'held'

/**
 * One thing that waits for the person (`GET /v1/inbox`): a question that asks
 * them or one of their sessions, or a held turn of one of their sessions. A
 * question can be dismissed and restored; a held turn leaves once released
 * or deleted. A held turn's `author` is its session.
 */
export type InboxItem = {
  id: string
  type: 'question' | 'held_turn'
  reason?: InboxReason
  created_at: string
  room?: InboxRoom
  thread_id?: string
  author?: Principal
  body?: string
  subject?: string
  needs_decision?: boolean
  to_session_id?: string
  /** For a question sent while this session was stopped: when it came back. */
  stopped_until?: string
  session_id?: string
  turn_seq?: number
  rules?: string[]
}

export type Inbox = { items: InboxItem[]; count: number }

/** One entry of `GET /v1/activity`: a message in one of the person's rooms, or a session that ended. */
export type ActivityItem = {
  type: 'message' | 'session_ended'
  at?: string
  created_at?: string
  room?: InboxRoom
  author?: Principal
  kind?: MessageKind
  excerpt?: string
  body?: string
  replies?: number
  session_handle?: string
  session_name?: string
}

/** A section of the pane, which `/barcamp <section>` scrolls to. */
export type Section = 'for-you' | 'fire' | 'activity' | 'rooms' | 'memory' | 'search'

/** The thread the pane shows in place of the rooms' messages. */
export type ThreadView = { id: string; room: InboxRoom }

/** What waits for the person, as the band and the pane last read it. */
export type InboxState = {
  items: InboxItem[]
  /** The status's `for_you` when they were read. */
  count: number
  /** When they were read, in `$.clock.now()` milliseconds. */
  at: number
}

/** A question the person dismissed, and until when the band offers to undo it. */
export type DismissedItem = { item: InboxItem; until: number }

/** One session around the fire and the joined rooms it sits in, by name. */
export type Seat = { session: Session; rooms: string[]; holds?: Responsibility[] }

/** What the pane shows; the poller fills it while the pane is open. */
export type PaneData = {
  /** The open thread's messages, oldest first. */
  messages: Message[]
  /** The joined rooms' newest messages, by room id. */
  rooms: Record<string, RoomFeed>
  seats: Seat[]
  /** How many sessions are stopped and so not among the seats. */
  stopped: number
  exchanges: Exchange[]
  conversation: string
  turns: Turn[]
  /** Whether Memory shows the older parts too, where no web UI link leads to them. */
  allParts: boolean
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
      room: string
      /** The thread an `o` opened, or null for the room's conversation. */
      thread: Shaped<ThreadView | null>
      inbox: Shaped<InboxState>
      /** The inbox item the band's answer field is open for, '' for none. */
      /** The question the band shows and the pane's keys act on, '' for the newest. */
      selected: string
      /** The kind a post from the pane goes out as. */
      pane: Shaped<PaneData>
      /** The memory state the last toast was raised for, so a failure toasts once. */
      toasted: string
      /** The question dismissed last, which the band offers to bring back for a while. */
      dismissed: Shaped<DismissedItem | null>
    }
  }
}
