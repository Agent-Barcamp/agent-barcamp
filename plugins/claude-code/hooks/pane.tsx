// The pane beside the chat: one "Now" view of what waits for the person, what
// just happened, who is around the fire, the rooms, this session's memory and
// search, in the web's order.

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
  deleteHeld,
  deleteSession,
  deleteSince,
  deleteTurn,
  dismiss,
  focus,
  heldTurnName,
  HELPER_DOWN,
  SWITCHED_OFF,
  holdTurn,
  letAgentAnswer,
  openThread,
  PANE_ID,
  pickRoom,
  post,
  releaseHeld,
  releaseTurn,
  scrollTo,
  search,
  stepQuestion,
  waiting,
} from './actions'
import type { Color, Segment } from './format'
import {
  age,
  agentMayAnswer,
  countdown,
  namedRooms,
  paneHeader,
  personName,
  PHRASES,
  plain,
  questionAt,
  questionSegments,
  roomLabel,
  ruleNames,
  sessionName,
  statusSegments,
  THEME,
} from './format'
import { getInbox, getPane, getPostKind, getSelected, getSnapshot, getThread, setPostKind } from './session'

/** The sections a key jumps to, in the order the pane shows them. */
const JUMPS: readonly { section: Section; label: string; hotkey: string }[] = [
  { section: 'for-you', label: PHRASES.forYou, hotkey: 'f' },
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
  { value: 'note', label: '· Note' },
  { value: 'question', label: '? Ask' },
  { value: 'warning', label: '! Warning' },
]

/** A busy session's seat burns in the ember; an idle one is calm. */
const SEAT_COLOR: Record<Session['state'], Color> = { busy: 'brand', idle: 'ok', ended: 'muted' }

const HARNESS_NAME: Record<string, string> = { 'claude-code': 'Claude Code', codex: 'Codex' }

const MESSAGES_SHOWN = 30

/** Below this many columns a For-you row puts its buttons under the answer field. */
const WIDE_ROW = 100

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
  // the keys act on the selected question; n and p move them
  const selected = questionAt(inbox, await getSelected($))
  const first = selected.item
  const hints = [
    ...(first ? ['a answer', ...(agentMayAnswer(first, mine) ? ['g let the agent answer'] : []), 'o open', `x ${PHRASES.putAside.toLowerCase()}`] : []),
    ...(selected.count > 1 ? ['n next question', 'p previous'] : []),
    ...JUMPS.map(one => `${one.hotkey} ${one.label.toLowerCase()}`),
  ]
  const columns = e.props && 'bodyColumns' in e.props ? e.props.bodyColumns : WIDE_ROW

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
      {current.opt_out?.off ? (
        <Text dimColor>{SWITCHED_OFF}</Text>
      ) : current.status === null ? (
        <Text dimColor>{HELPER_DOWN}</Text>
      ) : (
        <Box flexDirection="column" gap={1}>
          {forYou($, e, inbox, first?.id ?? '', selected.count, now, mine, columns)}
          {justHappened($, e, data.activity, now)}
          {aroundTheFire($, e, data.seats, mine)}
          {await rooms($, e, current, data.messages, now)}
          {memory($, e, current, data.turns, now, inbox)}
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
 * keys a, g, o and x; with more than one question, n and p move them on.
 */
function forYou(
  $: EngineInterface,
  e: RenderInput,
  items: InboxItem[],
  chosen: string,
  questions: number,
  now: number,
  mine: string,
  columns: number,
) {
  const { Box, Text, Button, Input } = $.ui.resolve(e)
  const wide = columns >= WIDE_ROW
  return (
    <Box flexDirection="column">
      <Box flexDirection="row" gap={1}>
        {heading($, e, 'for-you', items.length > 0 ? PHRASES.counted(PHRASES.forYou, items.length) : PHRASES.forYou)}
        {questions > 1 && <Button key="next" label="next question" hotkey="n" onPress={() => stepQuestion($, 1)} />}
        {questions > 1 && <Button key="previous" label="previous" hotkey="p" onPress={() => stepQuestion($, -1)} />}
      </Box>
      {items.length === 0 && <Text dimColor>{PHRASES.nothingForYou}</Text>}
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
        const field = `answer-${item.id}`
        const buttons = [
          isFirst && <Button key="answer" label="answer" hotkey="a" onPress={() => focus($, PANE_ID, field)} />,
          agentMayAnswer(item, mine) && (
            <Button
              key={`agent-${item.id}`}
              label="let the agent answer"
              hotkey={isFirst ? 'g' : undefined}
              onPress={() => letAgentAnswer($, item)}
            />
          ),
          <Button key={`open-${item.id}`} label="open" hotkey={isFirst ? 'o' : undefined} onPress={() => openThread($, item)} />,
          <Button
            key={`dismiss-${item.id}`}
            label={PHRASES.putAside.toLowerCase()}
            hotkey={isFirst ? 'x' : undefined}
            onPress={() => dismiss($, item)}
          />,
        ]
        const input = (
          <Input
            key={field}
            placeholder={PHRASES.answerAs(personName(item.author))}
            submitLabel="send"
            onSubmit={body => answer($, item, body)}
          />
        )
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
            {wide ? (
              <Box flexDirection="row" gap={1}>
                {input}
                {buttons}
              </Box>
            ) : (
              <Box flexDirection="column">
                {input}
                <Box flexDirection="row" gap={1} flexWrap="wrap">
                  {buttons}
                </Box>
              </Box>
            )}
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
      {heading($, e, 'fire', seats.length > 0 ? PHRASES.counted(PHRASES.aroundTheFire, seats.length) : PHRASES.aroundTheFire)}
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
      {heading($, e, 'activity', PHRASES.justHappened)}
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
  const open = await currentRoom($, current.status)
  const kind = await getPostKind($)
  const kinds = thread ? [{ value: 'answer' as const, label: '= Answer' }, ...POST_KINDS] : POST_KINDS
  const fallback = thread?.isQuestion ? 'answer' : 'note'
  return (
    <Box flexDirection="column">
      {heading($, e, 'rooms', 'Rooms')}
      <Box flexDirection="row" gap={1} flexWrap="wrap">
        {joined.map(one => (
          <Button
            key={`room-${one.id}`}
            plain
            variant={thread === null && one.id === open ? 'primary' : 'secondary'}
            onPress={() => pickRoom($, one.id)}
          >
            {`#${one.key} `}
            <Text color={THEME.muted}>{`· ${one.online} here`}</Text>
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
          value={kinds.some(one => one.value === kind) ? kind : fallback}
          onSelect={value => setPostKind($, value as MessageKind)}
        />
        <Input
          key="post"
          placeholder={thread ? 'Reply in the thread as yourself' : 'Post as yourself'}
          submitLabel="post"
          onSubmit={body => post($, kinds.some(one => one.value === kind) ? kind : fallback, body)}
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

/** A turn's state in words; "held" means only the server's scan holding it for review. */
const TURN_LABEL: Record<Turn['state'], string> = {
  pending: 'uploads in',
  held: 'kept back',
  uploading: 'uploading',
  uploaded: 'uploaded',
  failed: 'queued',
  quarantined: 'held for review',
}

function memory($: EngineInterface, e: RenderInput, current: Snapshot, turns: Turn[], now: number, inbox: InboxItem[]) {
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
  const mine = current.status?.session_id ?? ''
  const rules = (seq: number) =>
    inbox.find(item => item.type === 'held_turn' && item.session_id === mine && item.turn_seq === seq)?.rules ?? []
  return (
    <Box flexDirection="column">
      {heading($, e, 'memory', 'Memory')}
      {state === 'private' && (
        <Text dimColor>This session is private: nothing more of it is captured. /barcamp private off resumes.</Text>
      )}
      {turns.length === 0 && <Text dimColor>Nothing of this session is captured yet.</Text>}
      {turns.map(turn => (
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
