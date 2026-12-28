// The pane follows this session’s questions, exchanges, rooms and memory.

import type { EngineInterface, RenderInput } from 'claude-code'

import type {
  Exchange,
  InboxItem,
  Message,
  MessageKind,
  PaneData,
  RoomFeed,
  SearchHit,
  Seat,
  Section,
  Session,
  Snapshot,
  StatusRoom,
  ThreadView,
  Turn,
} from '../types'
import {
  closeThread,
  deleteHeld,
  deleteSession,
  deleteSince,
  deleteTurn,
  dismiss,
  heldTurnName,
  HELPER_DOWN,
  SWITCHED_OFF,
  holdTurn,
  letAgentAnswer,
  openThread,
  pickRoom,
  releaseHeld,
  releaseTurn,
  scrollTo,
  search,
  selectedRoom,
  MESSAGES_SHOWN,
  stepQuestion,
  waiting,
} from './actions'
import type { Color, Segment } from './format'
import {
  age,
  agentMayAnswer,
  countdown,
  displayLine,
  displayLines,
  holdsText,
  namedRooms,
  paneHeader,
  personName,
  PHRASES,
  plain,
  questionAt,
  questionSegments,
  roomLabel,
  ruleNames,
  seatState,
  stamp,
  sessionFields,
  sessionName,
  subtitleOf,
  ticketOf,
  statusSegments,
  THEME,
} from './format'
import { sessionURL, subjectOf } from './rows'
import { getInbox, getPane, getSelected, getSnapshot, getThread, updatePane } from './session'

/** The sections a key jumps to, in the order the pane shows them. */
const JUMPS: readonly { section: Section; label: string; hotkey: string }[] = [
  { section: 'for-you', label: PHRASES.forYou, hotkey: 'w' },
  {section: 'activity', label: 'Conversations', hotkey: 'c'},
  {section: 'fire', label: 'Sessions', hotkey: 's'},
  { section: 'rooms', label: 'Rooms', hotkey: 'r' },
  { section: 'memory', label: 'Memory', hotkey: 'm' },
  { section: 'search', label: 'Search', hotkey: '/' },
]

const KIND_MARK: Record<MessageKind, { mark: string; color: Color }> = {
  question: { mark: '?', color: 'question' },
  answer: { mark: '=', color: 'ok' },
  warning: { mark: '!', color: 'attention' },
  note: { mark: '·', color: 'muted' },
}

/** A busy session's seat burns in the ember; an idle one is calm. */
const SEAT_COLOR: Record<Session['state'], Color> = { busy: 'brand', idle: 'ok', away: 'muted', ended: 'muted' }

const HARNESS_NAME: Record<string, string> = { 'claude-code': 'Claude Code', codex: 'Codex' }

export async function drawPane($: EngineInterface, e: RenderInput) {
  const { Box, Text, Button } = $.ui.resolve(e)
  const current = await getSnapshot($)
  const now = await $.clock.now()

  // The desktop app's minimized pane: a glance only.
  if (e.props && 'placement' in e.props && e.props.placement === 'widget') {
    return <Text wrap="truncate-end">{plain(statusSegments(current, now, { waiting: await waiting($) }))}</Text>
  }

  const data = await getPane($)
  const inbox = (await getInbox($)).items
  const mine = current.status?.session_id ?? ''
  const own = data.seats.find(s => s.session.id === mine)?.session
  const subtitle = subtitleOf(own?.session_name, ticketOf(own))
  // the keys act on the selected question; n and p move them
  const selected = questionAt(inbox, await getSelected($))
  const first = selected.item
  const hints = [
    ...(first ? [...(agentMayAnswer(first, mine) ? ['g let the agent answer'] : []), 'o open', ...(first.needs_decision ? [] : [`x ${PHRASES.putAside.toLowerCase()}`])] : []),
    ...(selected.count > 1 ? ['n next question', 'p previous'] : []),
    ...JUMPS.map(one => `${one.hotkey} ${one.label.toLowerCase()}`),
  ]


  return (
    <Box flexDirection="column" gap={1}>
      <Box flexDirection="column">
        {segmentsText($, e, paneHeader(current, await selectedRoom($, current.status)))}
        {subtitle && <Text dimColor>{subtitle}</Text>}
        <Box flexDirection="row" gap={1}>
          {JUMPS.map(one => (
            <Button key={`jump-${one.section}`} label={one.label} hotkey={one.hotkey} onPress={() => scrollTo($, one.section)} />
          ))}
        </Box>
        {data.notice !== '' && <Text color="warning">{data.notice}</Text>}
      </Box>
      {current.opt_out?.off ? (
        <Text dimColor>{SWITCHED_OFF}</Text>
      ) : current.status === null ? (
        <Text dimColor>{HELPER_DOWN}</Text>
      ) : (
        <Box flexDirection="column" gap={1}>
          {forYou($, e, inbox, first?.id ?? '', selected.count, now, mine, data.exchanges.filter(m => m.waiting && m.author.session_id === mine))}
          {conversations($, e, data.exchanges, data.conversation, now)}
          {aroundTheFire($, e, data.seats, data.stopped, mine, data.exchanges, now)}
          {await rooms($, e, current, data, now)}
          {memory($, e, current, data, now, inbox)}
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

/**
 * What waits for the person. The selected question (`chosen`) carries the
 * keys g, o and x; with more than one question, n and p move them on.
 */
function forYou(
  $: EngineInterface,
  e: RenderInput,
  items: InboxItem[],
  chosen: string,
  questions: number,
  now: number,
  mine: string,
  outgoing: Exchange[],
) {
  const { Box, Text, Button } = $.ui.resolve(e)
  const count = items.length + outgoing.length
  return (
    <Box flexDirection="column">
      <Box flexDirection="row" gap={1}>
        {heading($, e, 'for-you', count > 0 ? PHRASES.counted(PHRASES.forYou, count) : PHRASES.forYou)}
        {questions > 1 && <Button key="next" label="next question" hotkey="n" onPress={() => stepQuestion($, 1)} />}
        {questions > 1 && <Button key="previous" label="previous" hotkey="p" onPress={() => stepQuestion($, -1)} />}
      </Box>
      {outgoing.map(m => <Button plain key={'sent-' + m.id} label={`→ you asked ${m.peer_handle ?? roomLabel(m.room)} · ${age(m.created_at,now)} · no answer yet  ${m.body}`} onPress={() => openThread($, {...m, type:'question'})} />)}
      {count === 0 && <Text dimColor>{PHRASES.nothingForYou}</Text>}
      {items.map(item => {
        if (item.type === 'held_turn') {
          const found = item.rules?.length ? `: ${ruleNames(item.rules)}` : ''
          return (
            <Box flexDirection="column">
              <Text color={THEME.attention} maxLines={2}>{`⚠ ${heldTurnName(item, mine)} is held for review${found}. Only you see it.`}</Text>
              <Box flexDirection="row" gap={1} flexWrap="wrap">
                <Button key={`release-${item.id}`} label="release" onPress={() => releaseHeld($, item)} />
                <Button key={`delete-${item.id}`} label="delete" onPress={() => deleteHeld($, item)} />
              </Box>
            </Box>
          )
        }
        const isFirst = item.id === chosen
        const buttons = [
          agentMayAnswer(item, mine) && (
            <Button
              key={`agent-${item.id}`}
              label="let the agent answer"
              hotkey={isFirst ? 'g' : undefined}
              onPress={() => letAgentAnswer($, item)}
            />
          ),
          <Button key={`open-${item.id}`} label="open" hotkey={isFirst ? 'o' : undefined} onPress={() => openThread($, item)} />,
          !item.needs_decision && <Button
            key={`dismiss-${item.id}`}
            label={PHRASES.putAside.toLowerCase()}
            hotkey={isFirst ? 'x' : undefined}
            onPress={() => dismiss($, item)}
          />,
        ]
        return (
          <Box flexDirection="column">
            <Text maxLines={2}>
              {isFirst && questions > 1 && <Text color={THEME.question}>› </Text>}
              {questionSegments(item, now, mine).map(segment => (
                <Text color={segment.color ? THEME[segment.color] : undefined} weight={segment.bold ? 'bold' : undefined}>
                  {segment.text}
                </Text>
              ))}
            </Text>
            <Box flexDirection="row" gap={1} flexWrap="wrap">{buttons}</Box>
          </Box>
        )
      })}
    </Box>
  )
}

function aroundTheFire(
  $: EngineInterface,
  e: RenderInput,
  seats: Seat[],
  stopped: number,
  mine: string,
  exchanges: Exchange[],
  now: number,
) {
  const { Box, Text } = $.ui.resolve(e)
  return (
    <Box flexDirection="column">
      {heading($, e, 'fire', seats.length > 0 ? PHRASES.counted(PHRASES.aroundTheFire, seats.length) : PHRASES.aroundTheFire)}
      {!seats.some(s => s.session.id !== mine) && <Text dimColor>Nobody else is here yet.</Text>}
      {seats.map(({ session, holds }) => [
        <Text wrap="truncate-end">
          <Text color={THEME[SEAT_COLOR[session.state]]}>{`● ${seatState(session, now)}`}</Text>
          <Text weight="bold">{` ${sessionName(session)}`}</Text>
          <Text color={THEME.muted}>
            {` ${[
              session.id === mine ? 'this session' : personName(session.owner),
              ...(ticketOf(session) ? [ticketOf(session)] : []),
              ...(session.session_handle && session.session_name ? [subtitleOf(session.session_name, ticketOf(session))] : []),
              ...(session.repo ? [session.repo] : []),
              ...(exchanges.some(m => m.peer_id === session.id || m.mentions?.includes(session.id)) ? ['talked'] : []),
              HARNESS_NAME[session.harness] ?? session.harness,
            ].join(' · ')}`}
          </Text>
        </Text>,
        holdsText(holds ?? [], session.repo) !== '' && (
          <Text wrap="truncate-end" color={THEME.muted}>{`  ${holdsText(holds ?? [], session.repo)}`}</Text>
        ),
      ])}
      {stopped > 0 && <Text dimColor>{PHRASES.stoppedSessions(stopped)}</Text>}
    </Box>
  )
}

function conversations($: EngineInterface, e: RenderInput, messages: Exchange[], selected: string, now: number) {
  const { Box, Text, Button } = $.ui.resolve(e)
  const groups = new Map<string, Exchange[]>()
  for (const message of messages) {
    const key = message.room.kind === 'direct' ? message.peer_id ?? message.room_id : message.room_id
    const list = groups.get(key) ?? []
    list.push(message)
    groups.set(key, list)
  }
  const opened = groups.get(selected)
  return (
    <Box flexDirection="column">
      {heading($, e, 'activity', PHRASES.counted('Conversations', groups.size))}
      {opened ? (
        <Box flexDirection="column">
          <Button key="close-exchange" label="back to conversations" onPress={() => updatePane($, {conversation: ''})} />
          {opened.map(m => <Text>{age(m.created_at, now)}  {author(m.author)}  {KIND_MARK[m.kind].mark} {m.body}</Text>)}
        </Box>
      ) : [...groups].sort((a,b) => b[1].at(-1)!.seq - a[1].at(-1)!.seq).map(([key, list]) => {
        const last = list.at(-1)!
        const name = last.room.kind === 'direct' ? last.peer_handle ?? 'Direct' : roomLabel(last.room)
        return <Button key={'exchange-' + key} plain label={`${name} ⇄ ${list.length} · ${age(last.created_at,now)}`} onPress={() => updatePane($, {conversation: key})} />
      })}
    </Box>
  )
}

/** A message's author: the person, and the session's name when a session wrote it. */
function author(who: Message['author'] | undefined): string {
  if (!who?.session_id) return personName(who)
  return sessionFields(who, personName(who)).join(' · ')
}

/**
 * The newest messages of the rooms `ids` as one list, newest first, ending
 * where a cut answer of one of them would leave a gap.
 */
function newestMessages(feeds: Record<string, RoomFeed>, ids: readonly string[]): Message[] {
  const floor = Math.max(0, ...ids.map(id => feeds[id]?.floor ?? 0))
  return ids
    .flatMap(id => feeds[id]?.messages ?? [])
    .filter(message => message.seq >= floor)
    .sort((a, b) => b.seq - a.seq)
    .slice(0, MESSAGES_SHOWN)
}

/** `3 here · 2 unread`; the server counts unread messages up to 100. */
function roomCounts(online: number, unread: number): string {
  if (unread === 0) return `${online} here`
  return `${online} here · ${unread >= 100 ? '100+' : unread} unread`
}

async function rooms($: EngineInterface, e: RenderInput, current: Snapshot, data: PaneData, now: number) {
  const { Box, Text, Button } = $.ui.resolve(e)
  const joined = namedRooms(current.status)
  const thread = await getThread($)
  if (joined.length === 0 && thread === null) {
    return (
      <Box flexDirection="column">
        {heading($, e, 'rooms', 'Rooms')}
        <Text dimColor>This session has joined no room yet.</Text>
      </Box>
    )
  }
  const selected = await selectedRoom($, current.status)
  const width = Math.max(0, ...joined.map(one => one.key.length))
  const listed = newestMessages(data.rooms, selected ? [selected] : joined.map(one => one.id))
  return (
    <Box flexDirection="column">
      {heading($, e, 'rooms', 'Rooms')}
      {joined.map(one => (
        <Button
          key={`room-${one.id}`}
          plain
          variant={thread === null && one.id === selected ? 'primary' : 'secondary'}
          onPress={() => pickRoom($, one.id)}
        >
          {`#${one.key.padEnd(width)}  `}
          <Text color={THEME.muted}>{roomCounts(one.online, data.rooms[one.id]?.unread ?? 0)}</Text>
        </Button>
      ))}
      {thread !== null && threadHead($, e, thread, selected)}
      {(thread === null ? listed : data.messages).length === 0 && <Text dimColor>No messages yet.</Text>}
      {thread === null
        ? listed.map(message => messageRow($, e, message, joined.find(one => one.id === message.room_id)!, width, now))
        : data.messages.slice(-MESSAGES_SHOWN).map(message => (
            <Text>
              <Text color={THEME[KIND_MARK[message.kind]?.color ?? 'muted']}>{KIND_MARK[message.kind]?.mark ?? '·'}</Text>
              <Text color={THEME.muted}>{` ${age(message.created_at, now)} `}</Text>
              <Text weight="bold">{displayLine(author(message.author), 160)}</Text>
              {message.mention_handles?.map(handle => ' @' + displayLine(handle, 40))}
              {`: ${message.subject ? `${subjectOf(message)} · ` : ''}${displayLines(message.body).join('\n')}`}
            </Text>
          ))}
    </Box>
  )
}

/** A message on one line: when, where, who and its subject; opening it shows it whole, with its thread. */
function messageRow(
  $: EngineInterface,
  e: RenderInput,
  message: Message,
  room: StatusRoom,
  width: number,
  now: number,
) {
  const { Box, Text, Button } = $.ui.resolve(e)
  const who = displayLine(message.author.session_handle || personName(message.author), 40)
  return (
    <Box key={`row-${message.id}`} flexDirection="row" gap={1}>
      <Box flexShrink={1}>
        <Text wrap="truncate-end">
          <Text color={THEME.muted}>{`${stamp(message.created_at, { now })} `}</Text>
          {`#${displayLine(room.key, width).padEnd(width)} `}
          <Text color={THEME[KIND_MARK[message.kind]?.color ?? 'muted']}>{KIND_MARK[message.kind]?.mark ?? '·'}</Text>
          <Text weight="bold">{` ${who}`}</Text>
          {` · ${subjectOf(message) || '(no text)'}`}
        </Text>
      </Box>
      <Button
        key={`read-${message.id}`}
        plain
        label="open ↗"
        onPress={() => openThread($, { ...message, room: { id: room.id, kind: room.kind, key: room.key } })}
      />
    </Box>
  )
}

function threadHead($: EngineInterface, e: RenderInput, thread: ThreadView, selected: string) {
  const { Box, Text, Button } = $.ui.resolve(e)
  return (
    <Box flexDirection="row" gap={1}>
      <Text color={THEME.muted}>{`Thread in ${roomLabel(thread.room)}`}</Text>
      <Button key="thread-back" label={selected ? 'back to the room' : 'back to all rooms'} onPress={() => closeThread($)} />
    </Box>
  )
}

/** A turn's state in words; "held" means only the server's scan holding it for review. */
const TURN_LABEL: Record<Turn['state'], string> = {
  pending: 'uploads in',
  held: 'kept back',
  uploading: 'uploading',
  uploaded: 'uploaded',
  failed: 'queued',
  quarantined: 'held for review',
}

/** How many of the newest parts Memory lists whatever their state. */
const PARTS_SHOWN = 3

function memory($: EngineInterface, e: RenderInput, current: Snapshot, data: PaneData, now: number, inbox: InboxItem[]) {
  const { Box, Text, Button, Link } = $.ui.resolve(e)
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
  const mine = current.status?.session_id ?? ''
  const rules = (seq: number) =>
    inbox.find(item => item.type === 'held_turn' && item.session_id === mine && item.turn_seq === seq)?.rules ?? []
  const newest = [...data.turns].sort((a, b) => b.turn_seq - a.turn_seq)
  // the web UI knows uploaded parts only, so any other stays listed however old
  const listed = newest.filter((turn, i) => i < PARTS_SHOWN || turn.state !== 'uploaded')
  const older = newest.length - listed.length
  const olderText = `${older} older ${older === 1 ? 'part' : 'parts'}`
  const web = sessionURL(current.status?.server, mine)
  const shown = web === undefined && data.allParts ? newest : listed
  return (
    <Box flexDirection="column">
      {heading($, e, 'memory', 'Memory')}
      {state === 'private' && (
        <Text dimColor>This session is private: nothing more of it is captured. /barcamp private off resumes.</Text>
      )}
      {data.turns.length === 0 && <Text dimColor>Nothing of this session is captured yet.</Text>}
      {shown.map(turn => (
        <Box flexDirection="row" gap={1}>
          <Text>
            {`part ${turn.turn_seq} `}
            <Text color={turn.state === 'failed' ? 'error' : turn.state === 'quarantined' ? 'warning' : undefined}>
              {TURN_LABEL[turn.state]}
              {turn.state === 'pending' && turn.upload_in_seconds !== undefined
                ? ` ${countdown(turn.upload_in_seconds - elapsed)}`
                : ''}
              {turn.state === 'quarantined' && rules(turn.turn_seq).length > 0 ? `: ${ruleNames(rules(turn.turn_seq))}` : ''}
            </Text>
            <Text dimColor>{turn.preview ? ` ${turn.preview}` : ''}</Text>
          </Text>
          {turn.state === 'pending' && (
            <Button key={`hold-${turn.turn_seq}`} label="keep back" onPress={() => holdTurn($, turn.turn_seq)} />
          )}
          {turn.state === 'held' && (
            <Button key={`release-${turn.turn_seq}`} label="let it upload" onPress={() => releaseTurn($, turn.turn_seq)} />
          )}
          {turn.state === 'quarantined' && (
            <Button key={`release-${turn.turn_seq}`} label="release" onPress={() => releaseTurn($, turn.turn_seq, true)} />
          )}
          <Button key={`delete-${turn.turn_seq}`} label="delete" onPress={() => deleteTurn($, turn.turn_seq)} />
        </Box>
      ))}
      {older > 0 && web !== undefined && (
        <Text dimColor>
          {`${olderText} · `}
          <Link href={web}>manage in web UI ↗</Link>
        </Text>
      )}
      {older > 0 && web === undefined && (
        <Button
          key="older-parts"
          plain
          label={`${olderText} · ${data.allParts ? 'hide' : 'show'}`}
          onPress={() => updatePane($, { allParts: !data.allParts })}
        />
      )}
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
          <Text weight="semibold">{author(hit.owner)}</Text>
          {`: ${hit.snippet}`}
        </Text>
      ))}
    </Box>
  )
}
