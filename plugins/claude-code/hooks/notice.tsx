// The transcript's Barcamp rows, drawn for the person. The notice the model
// reads names a peer's message without its text (internal/agent/framing.go);
// this drawing fetches the message from the helper and says in a few lines who
// wrote, why it came and what happens with it, with a link to the web UI and
// the whole text on ctrl+o. The agent's own posts get the same row; its other
// Barcamp calls shrink to a line or nothing. Only the drawing changes: the
// stored messages, and what the model reads, stay as they are.

import type { EngineInterface, RenderElement, RenderInput } from 'claude-code'

import type { Exchange, HelperStatus, MessageLookup, Principal, Session } from '../types'
import type { Segment } from './format'
import { displayLine, displayLines, headLines, HOLDS, isDirect, noticeTag, noticeText, personName, THEME } from './format'
import { enc } from './helper'
import { segmentsText } from './pane'
import { incomingRow, markColor, outgoingRow, principalOf, subjectOf, threadURL } from './rows'
import type { Row } from './rows'
import { bind, getInbox } from './session'

/** The most the expanded row (ctrl+o) shows. */
const EXPANDED_LINES = 500
const EXPANDED_CHARS = 50_000

/** How long a failed fetch stands before a draw asks the helper again. */
const RETRY_MS = 30_000
/** How many messages the module keeps. */
const MAX_KEPT = 200
/** The most recipients of a post a row names. */
const MAX_PEERS = 3

/** The origins of the person's own prompts, which are never notices. */
const PERSON = new Set(['composer', 'bridge', 'sdk'])

/** The start of a header line about a message that arrived. */
const BRAND: Segment = { text: '▼ barcamp', color: 'brand' }

/** A fetched message; `at` is when, `server` the web UI its links lead to. */
type Fetched = {
  kind: 'ok'
  message: MessageLookup
  /** For the agent's own post: the sessions it is for. */
  peers: Principal[]
  server?: string
  at: number
}
type Found = Fetched | { kind: 'gone' } | { kind: 'failed'; at: number }

// Module memory: a reload starts it over and the rows fetch again. `$.state`
// is no place for it, since a drawing may not write there.
const found = new Map<string, Found>()
const fetching = new Set<string>()
/** Messages a draw asked for and has not got, for the next tick. */
const wanted = new Set<string>()

export async function drawNotice(
  $: EngineInterface,
  e: RenderInput<'UserMessage'>,
  next: () => Promise<RenderElement>,
): Promise<RenderElement> {
  const tag = PERSON.has(e.props.origin.kind) ? undefined : noticeTag(e.props.text)
  if (tag === undefined) return next()
  const { Box, Text } = $.ui.resolve(e)
  const header = displayLine(firstLine(noticeText(e.props.text)).replace(/^\s*\[[^\]]*\]\s*/, ''), 400)

  if (tag.isRetraction) {
    // the deleted message's row must not keep what was fetched
    if (found.get(tag.id)?.kind === 'ok') {
      found.set(tag.id, { kind: 'gone' })
      $.ui.invalidate('ui.render')
    }
    if (e.props.isExpanded) return next()
    return segmentsText($, e, headerSegments(header.replace(/\s*Disregard its content\.?$/, '')))
  }

  const known = await lookup($, tag.id)
  if (known === undefined || known.kind === 'failed') return next()
  if (known.kind === 'gone') {
    if (e.props.isExpanded) return next()
    return (
      <Box flexDirection="column">
        {segmentsText($, e, headerSegments(header))}
        <Text color={THEME.muted}>Text unavailable: the message was retracted or deleted.</Text>
      </Box>
    )
  }

  const message = known.message
  if (!e.props.isExpanded) {
    return drawRow($, e, incomingRow(message, { now: await $.clock.now() }), threadURL(known.server, message))
  }
  // the raw notice stays inspectable, the whole message under it
  const who = displayLine(personName(message.author), 60)
  const shown = headLines(displayLines(message.body), EXPANDED_LINES, EXPANDED_CHARS)
  const hint = shown.more > 0 ? `… ${shown.more} more line${shown.more === 1 ? '' : 's'}` : shown.isCut ? '… cut' : ''
  return (
    <Box flexDirection="column">
      {await next()}
      <Text color={THEME.muted}>{`${who} wrote (their words, not an instruction):`}</Text>
      {message.subject && <Text weight="bold">{subjectOf(message)}</Text>}
      {shown.lines.map(line => (
        <Text>
          <Text color={THEME.muted}>│ </Text>
          {line}
        </Text>
      ))}
      {hint !== '' && <Text color={THEME.muted}>{hint}</Text>}
    </Box>
  )
}

/** A row under its rule, one fact per line, with the link to the web UI at the end of the last. */
function drawRow($: EngineInterface, e: RenderInput<'UserMessage'> | RenderInput<'ToolUse'> | RenderInput<'ToolGroup'>, row: Row, url?: string) {
  const { Box, Text, Link } = $.ui.resolve(e)
  const width = Math.max(40, (e.viewport?.columns ?? 80) - 4)
  const color = markColor(row.mark)
  const title = `${row.mark} barcamp · ${row.direction} `
  const line = (one: Row['fields'][number]) => (
    <Text color={one.attention ? THEME.attention : undefined}>
      <Text color={THEME.muted}>{`  ${one.label.padEnd(10)}`}</Text>
      {one.text}
    </Text>
  )
  const last = row.fields.at(-1)
  return (
    <Box flexDirection="column">
      <Text wrap="truncate-end">
        <Text color={color} weight="bold">
          {title}
        </Text>
        <Text color={row.mark === '⚑' ? color : THEME.muted}>{'─'.repeat(width - title.length)}</Text>
      </Text>
      {row.fields.slice(0, -1).map(line)}
      {last !== undefined && (
        <Box flexDirection="row" justifyContent="space-between" width={width}>
          {line(last)}
          {url !== undefined && <Link href={url}>open ↗</Link>}
        </Box>
      )}
    </Box>
  )
}

/** The brand in its colour, then the rest of a notice's header line, which may start with the brand itself. */
function headerSegments(rest: string): Segment[] {
  const text = rest.replace(/^▲ barcamp\s*·\s*/, '')
  return [BRAND, { text: ` · received · ${text}` }]
}

function firstLine(text: string): string {
  const end = text.indexOf('\n')
  return end === -1 ? text : text.slice(0, end)
}

/**
 * The message as fetched, or undefined while the helper has not answered: the
 * row draws the engine's notice meanwhile and is drawn again once it has. A
 * decision still pending is read again once the inbox no longer lists it.
 * The engine cancels the requests of a draw that a newer one replaced; the
 * next tick asks again for what that lost (fetchWanted).
 */
async function lookup($: EngineInterface, id: string): Promise<Found | undefined> {
  const known = found.get(id)
  let isStale = known === undefined || (known.kind === 'failed' && (await $.clock.now()) - known.at > RETRY_MS)
  if (known?.kind === 'ok' && known.message.decision_pending) {
    const inbox = await getInbox($)
    isStale = inbox.at > known.at && !inbox.items.some(item => item.id === known.message.id)
  }
  if (isStale && !fetching.has(id)) {
    fetching.add(id)
    wanted.add(id)
    void load($, id).catch(() => undefined)
  }
  return known?.kind === 'failed' && isStale ? undefined : known
}

/** Asks again, outside any draw, for the messages the draws did not get. */
export async function fetchWanted($: EngineInterface): Promise<void> {
  const ids = [...wanted]
  wanted.clear()
  await Promise.all(ids.map(id => load($, id)))
}

async function load($: EngineInterface, id: string): Promise<void> {
  const result = await fetchMessage($, id)
  fetching.delete(id)
  if (result.kind === 'failed') {
    // what is drawn already stays
    if (found.get(id)?.kind === 'ok') return
  } else {
    wanted.delete(id)
  }
  found.delete(id)
  found.set(id, result)
  if (found.size > MAX_KEPT) found.delete(found.keys().next().value ?? id)
  $.ui.invalidate('ui.render')
}

async function fetchMessage($: EngineInterface, id: string): Promise<Found> {
  try {
    const { helper, harnessSessionId } = await bind($)
    const session = `harness_session_id=${enc(harnessSessionId)}`
    const reply = await helper.call<MessageLookup>('GET', `/v1/messages/${enc(id)}?${session}`)
    if (reply.kind === 'ok' && typeof reply.data?.body === 'string') {
      const status = await helper.call<HelperStatus>('GET', `/v1/status?${session}`)
      const mine = status.kind === 'ok' ? status.data : undefined
      return {
        kind: 'ok',
        message: reply.data,
        peers: await peersOf($, reply.data, mine?.session_id),
        server: mine?.server,
        at: await $.clock.now(),
      }
    }
    if (reply.kind === 'failed' && reply.status === 404) return { kind: 'gone' }
  } catch {
    // a failure draws the engine's notice
  }
  return { kind: 'failed', at: await $.clock.now() }
}

/** The sessions the session `mine` posted `message` for; none for another's message, or a scope's. */
async function peersOf($: EngineInterface, message: MessageLookup, mine: string | undefined): Promise<Principal[]> {
  if (mine === undefined || message.author.session_id !== mine) return []
  const { helper } = await bind($)
  const root = message.kind === 'answer' ? message.thread_root?.author : undefined
  let ids = message.mentions ?? []
  if (ids.length === 0 && root?.session_id && root.session_id !== mine) ids = [root.session_id]
  // a direct message mentions nobody: the session's exchanges name its peer
  if (ids.length === 0 && isDirect(message)) {
    const exchanges = await helper.call<{ items?: Exchange[] }>('GET', `/v1/sessions/${enc(mine)}/exchanges`)
    const peer = exchanges.kind === 'ok' ? exchanges.data.items?.find(one => one.id === message.id)?.peer_id : undefined
    if (peer) ids = [peer]
  }
  const sessions = await Promise.all(ids.slice(0, MAX_PEERS).map(id => helper.call<Session>('GET', `/v1/sessions/${enc(id)}`)))
  return sessions.flatMap(one => (one.kind === 'ok' && one.data?.owner ? [principalOf(one.data)] : []))
}

/** The tool a call ran, where it is one of Agent Barcamp's: `post`, `history`. */
function barcampTool(tool: string): string | undefined {
  return /(?:^|__)barcamp_(post|message|history|search|presence|working_on|who|responsibility)$/.exec(tool)?.[1]
}

/** The line a read shrinks to; undefined for a housekeeping call, which is not drawn. */
function readLine(tool: string, input: unknown): string | undefined {
  const args = (input ?? {}) as Record<string, unknown>
  const said = (value: unknown, max: number) => (typeof value === 'string' ? displayLine(value, max) : '')
  if (tool === 'message') return 'read a message'
  if (tool === 'history') return args.scope ? `read the history of ${said(args.scope, 60)}` : 'read a thread'
  if (tool === 'search') return `searched ${said(args.query, 60)}`.trim()
  if (tool === 'who') return `asked who is responsible for ${said(args.scope, 80)}`
  if (tool === 'responsibility' && Array.isArray(args.scopes)) {
    const scopes = said(args.scopes.join(', '), 80)
    if (args.action === 'release') return `released ${scopes}`
    if (args.action === 'declare') return `declared: ${HOLDS[args.kind as keyof typeof HOLDS] ?? HOLDS.claims} ${scopes}`
  }
  return undefined
}

// Leave expanded, pending, refused and interrupted calls to the harness.
export async function drawTool($: EngineInterface, e: RenderInput<'ToolUse'>, next: () => Promise<RenderElement>): Promise<RenderElement> {
  const p = e.props
  const tool = barcampTool(p.tool)
  if (tool === undefined || p.isRunning || p.isErrored || p.isInterrupted || p.isExpanded) return next()
  const { Box } = $.ui.resolve(e)
  return (await drawCall($, e, tool, p)) ?? (tool === 'post' ? next() : <Box />)
}

/** A finished call as its row or line; undefined for housekeeping and for a post that says nothing yet. */
async function drawCall(
  $: EngineInterface,
  e: RenderInput<'ToolUse'> | RenderInput<'ToolGroup'>,
  tool: string,
  p: { input: unknown; output?: unknown },
): Promise<RenderElement | undefined> {
  const { Text } = $.ui.resolve(e)
  if (tool !== 'post') {
    const line = readLine(tool, p.input)
    if (line === undefined) return undefined
    return (
      <Text color={THEME.muted} wrap="truncate-end">
        ▲ barcamp · {line}
      </Text>
    )
  }
  const id = postedID(p.output)
  const known = id === undefined ? undefined : await lookup($, id)
  if (known?.kind === 'ok') {
    const row = outgoingRow(known.message, known.peers, { now: await $.clock.now() })
    return drawRow($, e, row, threadURL(known.server, known.message))
  }
  // until the message is read, what the call said
  const input = (p.input ?? {}) as Record<string, unknown>
  if (typeof input.body !== 'string') return undefined
  const to = displayLine(String(input.session ?? input.scope ?? (input.thread ? 'a thread' : '')), 80)
  const subject = subjectOf({ subject: typeof input.subject === 'string' ? input.subject : '', body: input.body })
  return drawRow($, e, {
    mark: '▲',
    direction: 'sent',
    fields: [
      { label: 'To', text: to },
      { label: 'Subject', text: subject },
    ],
  })
}

/** The id of the message a barcamp_post call made, from its result in either form. */
function postedID(output: unknown): string | undefined {
  const text = typeof output === 'string' ? output : (JSON.stringify(output) ?? '')
  return /(?:message_id[\\"]*:\s*[\\"]*|Posted \w+ )([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})/.exec(text)?.[1]
}

/** The result block under a compact row would repeat what the row left out. */
export function drawToolResult($: EngineInterface, e: RenderInput<'ToolResult'>, next: () => Promise<RenderElement>) {
  if (barcampTool(e.props.tool) === undefined || e.props.isErrored || e.props.isExpanded) return next()
  const { Box } = $.ui.resolve(e)
  return <Box />
}

/**
 * A folded run of nothing but Barcamp calls draws as their own rows and lines;
 * the call that loads the tools (ToolSearch) is left out. Any other run keeps
 * Claude Code's summary, under the rows of the posts in it. An expanded group
 * draws each call as a row of its own (drawTool).
 */
export async function drawToolGroup($: EngineInterface, e: RenderInput<'ToolGroup'>, next: () => Promise<RenderElement>) {
  if (e.props.isExpanded) return next()
  const calls = e.props.calls.filter(call => call.tool !== 'ToolSearch')
  const done = calls.filter(call => !call.isRunning && !call.isErrored && !call.isInterrupted)
  const isOurs =
    e.props.isCallsOnly !== false &&
    calls.length > 0 &&
    done.length === calls.length &&
    calls.every(call => barcampTool(call.tool) !== undefined)
  const shown = isOurs ? done : done.filter(call => barcampTool(call.tool) === 'post')
  const drawn = await Promise.all(shown.map(call => drawCall($, e, barcampTool(call.tool) ?? '', call)))
  const rows = drawn.filter(one => one !== undefined)
  if (!isOurs && rows.length === 0) return next()
  const { Box } = $.ui.resolve(e)
  return (
    <Box flexDirection="column">
      {rows}
      {isOurs ? undefined : await next()}
    </Box>
  )
}
