// The pane beside the chat: Rooms, Online, Memory and Search.

import type { EngineInterface, RenderInput } from 'claude-code'

import type { Message, MessageKind, Presence, SearchHit, Session, Snapshot, Tab, Turn } from '../types'
import {
  currentRoom,
  deleteSession,
  deleteSince,
  deleteTurn,
  holdTurn,
  pickRoom,
  post,
  releaseTurn,
  search,
  switchTab,
} from './actions'
import type { Color, Segment } from './format'
import { attributeText, clockTime, countdown, joinedRooms, paneHeader, plain, roomNames, statusSegments, THEME } from './format'
import { getPane, getPostKind, getSnapshot, getTab, setPostKind } from './session'

const TABS: readonly { id: Tab; label: string; hotkey: string }[] = [
  { id: 'rooms', label: 'Rooms', hotkey: 'r' },
  { id: 'online', label: 'Online', hotkey: 'o' },
  { id: 'memory', label: 'Memory', hotkey: 'm' },
  { id: 'search', label: 'Search', hotkey: 's' },
]

const KIND_MARK: Record<MessageKind, { mark: string; color: Color }> = {
  question: { mark: '?', color: 'question' },
  answer: { mark: '=', color: 'ok' },
  warning: { mark: '!', color: 'attention' },
  note: { mark: '·', color: 'muted' },
}

/** A busy session's seat burns in the ember; an idle one is calm. */
const SEAT_COLOR: Record<Session['state'], Color> = { busy: 'brand', idle: 'ok', ended: 'muted' }

const MESSAGES_SHOWN = 30

export async function drawPane($: EngineInterface, e: RenderInput) {
  const { Box, Text, Button } = $.ui.resolve(e)
  const current = await getSnapshot($)
  const now = await $.clock.now()

  // The desktop app's minimized pane: a glance only.
  if (e.props && 'placement' in e.props && e.props.placement === 'widget') {
    return <Text wrap="truncate-end">{plain(statusSegments(current, now))}</Text>
  }

  const shown = await getTab($)
  const data = await getPane($)

  return (
    <Box flexDirection="column">
      {segmentsText($, e, paneHeader(current, await currentRoom($, current.status)))}
      <Box flexDirection="row" gap={1}>
        {TABS.map(one => (
          <Button
            key={`tab-${one.id}`}
            label={one.label}
            hotkey={one.hotkey}
            variant={one.id === shown ? 'primary' : 'secondary'}
            onPress={() => switchTab($, one.id)}
          />
        ))}
      </Box>
      {data.notice !== '' && <Text color="warning">{data.notice}</Text>}
      {current.status === null ? (
        <Text dimColor>
          The Agent Barcamp helper is not running on this machine. It starts with the next session;
          see docs/plugins.md, Troubleshooting.
        </Text>
      ) : shown === 'rooms' ? (
        await rooms($, e, current, data.messages)
      ) : shown === 'online' ? (
        online($, e, data.presence)
      ) : shown === 'memory' ? (
        memory($, e, current, data.turns, now)
      ) : (
        searchTab($, e, data.query, data.hits)
      )}
      <Text color={THEME.muted}>{TABS.map(one => `${one.hotkey} ${one.label.toLowerCase()}`).join(' · ')}</Text>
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

async function rooms($: EngineInterface, e: RenderInput, current: Snapshot, messages: Message[]) {
  const { Box, Text, Button, Input, Select } = $.ui.resolve(e)
  const joined = joinedRooms(current.status)
  if (joined.length === 0) return <Text dimColor>This session has joined no room yet.</Text>
  const open = await currentRoom($, current.status)
  const kind = await getPostKind($)
  const names = roomNames(joined)
  return (
    <Box flexDirection="column">
      <Box flexDirection="row" gap={1} flexWrap="wrap">
        {joined.map((one, i) => (
          <Button
            key={`room-${one.id}`}
            plain
            variant={one.id === open ? 'primary' : 'secondary'}
            onPress={() => pickRoom($, one.id)}
          >
            {`#${names[i] ?? one.key} `}
            <Text color={THEME.muted}>{String(one.online)}</Text>
          </Button>
        ))}
      </Box>
      {messages.length === 0 && <Text dimColor>No messages yet.</Text>}
      {messages.slice(-MESSAGES_SHOWN).map(message => (
        <Text>
          <Text color={THEME[KIND_MARK[message.kind]?.color ?? 'muted']}>{KIND_MARK[message.kind]?.mark ?? '·'}</Text>
          <Text color={THEME.muted}>{` ${clockTime(message.created_at)} `}</Text>
          <Text weight="bold">{message.author.display_name ?? message.author.person}</Text>
          {message.author.session_id ? <Text color={THEME.muted}> (agent)</Text> : ''}
          {`: ${message.body}`}
        </Text>
      ))}
      <Box flexDirection="row" gap={1}>
        <Select
          key="post-kind"
          options={[
            { value: 'note', label: 'note' },
            { value: 'question', label: 'question' },
            { value: 'warning', label: 'warning' },
          ]}
          value={kind}
          onSelect={value => setPostKind($, value as MessageKind)}
        />
        <Input
          key="post"
          placeholder="Post as yourself"
          submitLabel="post"
          onSubmit={body => post($, kind, body)}
        />
      </Box>
    </Box>
  )
}

function online($: EngineInterface, e: RenderInput, presence: Presence[]) {
  const { Box, Text } = $.ui.resolve(e)
  if (presence.length === 0) return <Text dimColor>Nobody else is here yet.</Text>
  const people = new Map<string, Presence[]>()
  for (const one of presence) {
    const name = one.session.owner.display_name ?? one.session.owner.person
    people.set(name, [...(people.get(name) ?? []), one])
  }
  return (
    <Box flexDirection="column">
      {[...people.entries()].map(([name, sessions]) => (
        <Box flexDirection="column">
          <Text weight="semibold">{name}</Text>
          {sessions.map(({ session }) => (
            <Text>
              {'  '}
              {[session.harness, session.repo, attributeText(session.attributes)].filter(Boolean).join(' · ')}{' '}
              <Text color={THEME[SEAT_COLOR[session.state]]}>{`● ${session.state}`}</Text>
            </Text>
          ))}
        </Box>
      ))}
    </Box>
  )
}

const TURN_LABEL: Record<Turn['state'], string> = {
  pending: 'waits',
  held: 'held',
  uploading: 'uploading',
  uploaded: 'uploaded',
  failed: 'queued',
  quarantined: 'quarantined',
}

function memory($: EngineInterface, e: RenderInput, current: Snapshot, turns: Turn[], now: number) {
  const { Box, Text, Button } = $.ui.resolve(e)
  const state = current.status?.memory?.state ?? 'off'
  if (state === 'off') return <Text dimColor>Memory capture is not enabled for this session.</Text>
  const elapsed = Math.max(0, (now - current.at) / 1000)
  return (
    <Box flexDirection="column">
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

function searchTab($: EngineInterface, e: RenderInput, query: string, hits: SearchHit[]) {
  const { Box, Text, Input } = $.ui.resolve(e)
  return (
    <Box flexDirection="column">
      <Input
        key="search"
        placeholder="Search chat and session memory"
        value={query}
        submitLabel="search"
        onSubmit={q => search($, q)}
      />
      {hits.map(hit => (
        <Text>
          <Text dimColor>{`[${hit.type}] ${hit.repo ?? ''} `}</Text>
          <Text weight="semibold">{hit.owner.display_name ?? hit.owner.person}</Text>
          {`: ${hit.snippet}`}
        </Text>
      ))}
    </Box>
  )
}
