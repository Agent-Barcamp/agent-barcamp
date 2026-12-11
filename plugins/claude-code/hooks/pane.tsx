// The pane beside the chat: one "Now" view of what waits for the person, who
// is around the fire, what just happened, the rooms, this session's memory and
// search.

import type { EngineInterface, RenderInput } from 'claude-code'

import type {
  ActivityItem,
  InboxItem,
  Message,
  MessageKind,
  SearchHit,
  Seat,
  Section,
  Session,
  Snapshot,
  ThreadView,
  Turn,
} from '../types'
import {
  answer,
  closeThread,
  currentRoom,
  deleteSession,
  deleteSince,
  deleteTurn,
  dismiss,
  focus,
  holdTurn,
  letAgentAnswer,
  openThread,
  PANE_ID,
  pickRoom,
  post,
  releaseTurn,
  scrollTo,
  search,
} from './actions'
import type { Color, Segment } from './format'
import {
  age,
  countdown,
  joinedRooms,
  paneHeader,
  personName,
  plain,
  questionSegments,
  roomLabel,
  roomNames,
  sessionName,
  statusSegments,
  THEME,
} from './format'
import { getInbox, getPane, getPostKind, getSnapshot, getThread, setPostKind } from './session'

/** The sections a key jumps to, in the order the pane shows them. */
const JUMPS: readonly { section: Section; label: string; hotkey: string }[] = [
  { section: 'for-you', label: 'For you', hotkey: 'f' },
  { section: 'rooms', label: 'Rooms', hotkey: 'r' },
  { section: 'memory', label: 'Memory', hotkey: 'm' },
  { section: 'search', label: 'Search', hotkey: 's' },
]

const KIND_MARK: Record<MessageKind, { mark: string; color: Color }> = {
  question: { mark: '?', color: 'question' },
  answer: { mark: '=', color: 'ok' },
  warning: { mark: '!', color: 'attention' },
  note: { mark: '·', color: 'muted' },
}

/** What the composer posts as, in the words of the contract. */
const POST_KINDS: readonly { value: MessageKind; label: string }[] = [
  { value: 'note', label: 'Note' },
  { value: 'question', label: '? Ask' },
  { value: 'warning', label: '! Warn everyone' },
]

/** A busy session's seat burns in the ember; an idle one is calm. */
const SEAT_COLOR: Record<Session['state'], Color> = { busy: 'brand', idle: 'ok', ended: 'muted' }

const HARNESS_NAME: Record<string, string> = { 'claude-code': 'Claude Code', codex: 'Codex' }

const MESSAGES_SHOWN = 30

export async function drawPane($: EngineInterface, e: RenderInput) {
  const { Box, Text, Button } = $.ui.resolve(e)
  const current = await getSnapshot($)
  const now = await $.clock.now()

  // The desktop app's minimized pane: a glance only.
  if (e.props && 'placement' in e.props && e.props.placement === 'widget') {
    return <Text wrap="truncate-end">{plain(statusSegments(current, now))}</Text>
  }

  const data = await getPane($)
  const inbox = (await getInbox($)).items
  const hasQuestion = inbox.some(item => item.type === 'question')
  const hints = [
    ...(hasQuestion ? ['a answer', 'g let the agent answer', 'o open', 'x later'] : []),
    ...JUMPS.map(one => `${one.hotkey} ${one.label.toLowerCase()}`),
  ]

  return (
    <Box flexDirection="column" gap={1}>
      <Box flexDirection="column">
        {segmentsText($, e, paneHeader(current, await currentRoom($, current.status)))}
        <Box flexDirection="row" gap={1}>
          {JUMPS.map(one => (
            <Button key={`jump-${one.section}`} label={one.label} hotkey={one.hotkey} onPress={() => scrollTo($, one.section)} />
          ))}
        </Box>
        {data.notice !== '' && <Text color="warning">{data.notice}</Text>}
      </Box>
      {current.status === null ? (
        <Text dimColor>
          The Agent Barcamp helper is not running on this machine. It starts with the next session;
          see docs/plugins.md, Troubleshooting.
        </Text>
      ) : (
        <Box flexDirection="column" gap={1}>
          {forYou($, e, inbox, now)}
          {aroundTheFire($, e, data.seats, current.status.session_id ?? '')}
          {justHappened($, e, data.activity, now)}
          {await rooms($, e, current, data.messages, now)}
          {memory($, e, current, data.turns, now)}
          {searchSection($, e, data.query, data.hits)}
        </Box>
      )}
      <Text color={THEME.muted}>{hints.join(' · ')}</Text>
    </Box>
  )
}

/** Runs of text in their roles' colours, on one truncated row. */
export function segmentsText($: EngineInterface, e: RenderInput, segments: readonly Segment[]) {
  const { Text } = $.ui.resolve(e)
  return (
    <Text wrap="truncate-end">
      {segments.map(segment => (
        <Text color={segment.color ? THEME[segment.color] : undefined} weight={segment.bold ? 'bold' : undefined}>
          {segment.text}
        </Text>
      ))}
    </Text>
  )
}

/** A section's head, the place a jump scrolls to. */
function heading($: EngineInterface, e: RenderInput, section: Section, title: string) {
  const { Box, Text } = $.ui.resolve(e)
  return (
    <Box key={`section-${section}`}>
      <Text weight="bold">{title}</Text>
    </Box>
  )
}

function forYou($: EngineInterface, e: RenderInput, items: InboxItem[], now: number) {
  const { Box, Text, Button, Input } = $.ui.resolve(e)
  const firstQuestion = items.find(item => item.type === 'question')?.id
  return (
    <Box flexDirection="column">
      {heading($, e, 'for-you', items.length > 0 ? `For you (${items.length})` : 'For you')}
      {items.length === 0 && <Text dimColor>Nothing waits for you.</Text>}
      {items.map(item => {
        if (item.type === 'held_turn') {
          return (
            <Box flexDirection="row" gap={1}>
              <Text color={THEME.attention}>{`⚠ Turn ${item.turn_seq ?? '?'} of a session of yours is held for review`}</Text>
              <Button key={`review-${item.id}`} label="review" onPress={() => scrollTo($, 'memory')} />
              <Button key={`later-${item.id}`} label="later" onPress={() => dismiss($, item)} />
            </Box>
          )
        }
        const isFirst = item.id === firstQuestion
        const field = `answer-${item.id}`
        return (
          <Box flexDirection="column">
            {segmentsText($, e, questionSegments(item, now))}
            <Box flexDirection="row" gap={1}>
              <Input
                key={field}
                placeholder={`Answer ${personName(item.author)} as yourself`}
                submitLabel="send"
                onSubmit={body => answer($, item, body)}
              />
              {isFirst && <Button key="answer" label="answer" hotkey="a" onPress={() => focus($, PANE_ID, field)} />}
              <Button
                key={`agent-${item.id}`}
                label="let the agent answer"
                hotkey={isFirst ? 'g' : undefined}
                onPress={() => letAgentAnswer($, item)}
              />
              <Button key={`open-${item.id}`} label="open" hotkey={isFirst ? 'o' : undefined} onPress={() => openThread($, item)} />
              <Button key={`later-${item.id}`} label="later" hotkey={isFirst ? 'x' : undefined} onPress={() => dismiss($, item)} />
            </Box>
          </Box>
        )
      })}
    </Box>
  )
}

function aroundTheFire($: EngineInterface, e: RenderInput, seats: Seat[], mine: string) {
  const { Box, Text } = $.ui.resolve(e)
  return (
    <Box flexDirection="column">
      {heading($, e, 'fire', 'Around the fire')}
      {seats.length <= 1 && <Text dimColor>Nobody else is here yet.</Text>}
      {seats.map(({ session, rooms }) => (
        <Text wrap="truncate-end">
          <Text color={THEME[SEAT_COLOR[session.state]]}>{`● ${session.state}`}</Text>
          <Text weight="bold">{` ${sessionName(session)}`}</Text>
          <Text color={THEME.muted}>
            {` ${[
              session.id === mine ? 'this session' : personName(session.owner),
              ...rooms,
              HARNESS_NAME[session.harness] ?? session.harness,
            ].join(' · ')}`}
          </Text>
        </Text>
      ))}
    </Box>
  )
}

function justHappened($: EngineInterface, e: RenderInput, activity: ActivityItem[], now: number) {
  const { Box, Text } = $.ui.resolve(e)
  return (
    <Box flexDirection="column">
      {heading($, e, 'activity', 'Just happened')}
      {activity.length === 0 && <Text dimColor>Nothing yet.</Text>}
      {activity.map(item => {
        const when = age(item.at ?? item.created_at ?? '', now)
        if (item.type === 'session_ended') {
          return (
            <Text wrap="truncate-end">
              <Text color={THEME.muted}>{`${when} `}</Text>
              {`${item.session_name ?? 'a session'} ended`}
            </Text>
          )
        }
        const kind = KIND_MARK[item.kind ?? 'note'] ?? KIND_MARK.note
        const replies = item.replies ? ` · ${item.replies} ${item.replies === 1 ? 'reply' : 'replies'}` : ''
        return (
          <Text wrap="truncate-end">
            <Text color={THEME.muted}>{`${when} `}</Text>
            <Text color={THEME[kind.color]}>{`${kind.mark} `}</Text>
            <Text weight="bold">{author(item.author)}</Text>
            <Text color={THEME.muted}>{` in ${roomLabel(item.room)}  `}</Text>
            {item.excerpt ?? item.body ?? ''}
            <Text color={THEME.muted}>{replies}</Text>
          </Text>
        )
      })}
    </Box>
  )
}

/** A message's author: the person, and the session's name when a session wrote it. */
function author(who: Message['author'] | undefined): string {
  if (!who?.session_id) return personName(who)
  return `${personName(who)} · ${who.session_name ?? 'agent'}`
}

async function rooms($: EngineInterface, e: RenderInput, current: Snapshot, messages: Message[], now: number) {
  const { Box, Text, Button, Input, Select } = $.ui.resolve(e)
  const joined = joinedRooms(current.status)
  const thread = await getThread($)
  if (joined.length === 0 && thread === null) {
    return (
      <Box flexDirection="column">
        {heading($, e, 'rooms', 'Rooms')}
        <Text dimColor>This session has joined no room yet.</Text>
      </Box>
    )
  }
  const open = await currentRoom($, current.status)
  const kind = await getPostKind($)
  const names = roomNames(joined)
  const kinds = thread ? [{ value: 'answer' as const, label: '= Answer' }, ...POST_KINDS] : POST_KINDS
  return (
    <Box flexDirection="column">
      {heading($, e, 'rooms', 'Rooms')}
      <Box flexDirection="row" gap={1} flexWrap="wrap">
        {joined.map((one, i) => (
          <Button
            key={`room-${one.id}`}
            plain
            variant={thread === null && one.id === open ? 'primary' : 'secondary'}
            onPress={() => pickRoom($, one.id)}
          >
            {`#${names[i] ?? one.key} `}
            <Text color={THEME.muted}>{String(one.online)}</Text>
          </Button>
        ))}
      </Box>
      {thread !== null && threadHead($, e, thread)}
      {messages.length === 0 && <Text dimColor>No messages yet.</Text>}
      {messages.slice(-MESSAGES_SHOWN).map(message => (
        <Text>
          <Text color={THEME[KIND_MARK[message.kind]?.color ?? 'muted']}>{KIND_MARK[message.kind]?.mark ?? '·'}</Text>
          <Text color={THEME.muted}>{` ${age(message.created_at, now)} `}</Text>
          <Text weight="bold">{author(message.author)}</Text>
          {`: ${message.body}`}
        </Text>
      ))}
      <Box flexDirection="row" gap={1}>
        <Select
          key="post-kind"
          options={kinds.map(one => ({ value: one.value, label: one.label }))}
          value={kinds.some(one => one.value === kind) ? kind : 'note'}
          onSelect={value => setPostKind($, value as MessageKind)}
        />
        <Input
          key="post"
          placeholder={thread ? 'Reply in the thread as yourself' : 'Post as yourself'}
          submitLabel="post"
          onSubmit={body => post($, kind, body)}
        />
      </Box>
    </Box>
  )
}

function threadHead($: EngineInterface, e: RenderInput, thread: ThreadView) {
  const { Box, Text, Button } = $.ui.resolve(e)
  return (
    <Box flexDirection="row" gap={1}>
      <Text color={THEME.muted}>{`Thread in ${roomLabel(thread.room)}`}</Text>
      <Button key="thread-back" label="back to the room" onPress={() => closeThread($)} />
    </Box>
  )
}

const TURN_LABEL: Record<Turn['state'], string> = {
  pending: 'waits',
  held: 'held',
  uploading: 'uploading',
  uploaded: 'uploaded',
  failed: 'queued',
  quarantined: 'held for review',
}

function memory($: EngineInterface, e: RenderInput, current: Snapshot, turns: Turn[], now: number) {
  const { Box, Text, Button } = $.ui.resolve(e)
  const state = current.status?.memory?.state ?? 'off'
  if (state === 'off') {
    return (
      <Box flexDirection="column">
        {heading($, e, 'memory', 'Memory')}
        <Text dimColor>Memory capture is not enabled for this session.</Text>
      </Box>
    )
  }
  const elapsed = Math.max(0, (now - current.at) / 1000)
  return (
    <Box flexDirection="column">
      {heading($, e, 'memory', 'Memory')}
      {state === 'private' && (
        <Text dimColor>This session is private: no further turns are captured. /barcamp private off resumes.</Text>
      )}
      {turns.length === 0 && <Text dimColor>No turns captured yet.</Text>}
      {turns.map(turn => (
        <Box flexDirection="row" gap={1}>
          <Text>
            {`turn ${turn.turn_seq} `}
            <Text color={turn.state === 'failed' ? 'error' : turn.state === 'quarantined' ? 'warning' : undefined}>
              {TURN_LABEL[turn.state]}
              {turn.state === 'pending' && turn.upload_in_seconds !== undefined
                ? ` ${countdown(turn.upload_in_seconds - elapsed)}`
                : ''}
            </Text>
            <Text dimColor>{turn.preview ? ` ${turn.preview}` : ''}</Text>
          </Text>
          {turn.state === 'pending' && (
            <Button key={`hold-${turn.turn_seq}`} label="hold" onPress={() => holdTurn($, turn.turn_seq)} />
          )}
          {turn.state === 'held' && (
            <Button key={`release-${turn.turn_seq}`} label="release" onPress={() => releaseTurn($, turn.turn_seq)} />
          )}
          <Button key={`delete-${turn.turn_seq}`} label="delete" onPress={() => deleteTurn($, turn.turn_seq)} />
        </Box>
      ))}
      <Box flexDirection="row" gap={1}>
        <Button key="delete-since" label="Delete since…" onPress={() => deleteSince($)} />
        <Button key="delete-session" label="Delete this session" onPress={() => deleteSession($)} />
      </Box>
    </Box>
  )
}

const HIT_LABEL: Record<SearchHit['type'], string> = { message: 'chat', turn: 'session' }

function searchSection($: EngineInterface, e: RenderInput, query: string, hits: SearchHit[]) {
  const { Box, Text, Input } = $.ui.resolve(e)
  return (
    <Box flexDirection="column">
      {heading($, e, 'search', 'Search')}
      <Input
        key="search"
        placeholder="Search chat and session memory"
        value={query}
        submitLabel="search"
        onSubmit={q => search($, q)}
      />
      {hits.map(hit => (
        <Text>
          <Text dimColor>{`[${HIT_LABEL[hit.type] ?? hit.type}] ${hit.repo ?? ''} `}</Text>
          <Text weight="semibold">{personName(hit.owner)}</Text>
          {`: ${hit.snippet}`}
        </Text>
      ))}
    </Box>
  )
}
