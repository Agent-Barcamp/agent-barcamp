// The transcript row of a wake notice, drawn for the person. The notice the
// model reads names a peer's message without its text (internal/agent/framing.go);
// this drawing fetches the text from the helper and shows it in the row, as
// the peer's words. Only the drawing changes: the stored message, and what
// the model reads, stay the notice.

import type { EngineInterface, RenderElement, RenderInput } from 'claude-code'

import type { MessageLookup, Session } from '../types'
import type { Segment } from './format'
import { displayLine, displayLines, headLines, noticeTag, personName, roomLabel, subtitleOf, THEME, ticketOf } from './format'
import { enc } from './helper'
import { segmentsText } from './pane'
import { bind, getPane } from './session'

/** The most of a message the compact row shows. */
const COMPACT_LINES = 6
const COMPACT_CHARS = 600
/** The most the expanded row (ctrl+o) shows. */
const EXPANDED_LINES = 500
const EXPANDED_CHARS = 50_000

/** How long a failed fetch stands before a draw asks the helper again. */
const RETRY_MS = 30_000
/** How many messages the module keeps. */
const MAX_KEPT = 200

/** The origins of the person's own prompts, which are never notices. */
const PERSON = new Set(['composer', 'bridge', 'sdk'])

const BRAND: Segment = { text: '▲ barcamp', color: 'brand' }

type Found = { kind: 'ok'; message: MessageLookup } | { kind: 'gone' } | { kind: 'failed'; at: number }

// Module memory: a reload starts it over and the rows fetch again. `$.state`
// is no place for it, since a drawing may not write there.
const found = new Map<string, Found>()
const fetching = new Set<string>()

export async function drawNotice(
  $: EngineInterface,
  e: RenderInput<'UserMessage'>,
  next: () => Promise<RenderElement>,
): Promise<RenderElement> {
  const tag = PERSON.has(e.props.origin.kind) ? undefined : noticeTag(e.props.text)
  if (tag === undefined) return next()
  const { Box, Text } = $.ui.resolve(e)
  const header = displayLine(firstLine(e.props.text).replace(/^\s*\[[^\]]*\]\s*/, ''), 400)

  if (tag.isRetraction) {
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
  const who = displayLine(personName(message.author), 60)
  const shown = e.props.isExpanded
    ? headLines(displayLines(message.body), EXPANDED_LINES, EXPANDED_CHARS)
    : headLines(displayLines(message.body), COMPACT_LINES, COMPACT_CHARS)
  const hint = shown.more > 0 ? `… ${shown.more} more line${shown.more === 1 ? '' : 's'}` : shown.isCut ? '… cut' : ''
  const body = (
    <Box flexDirection="column">
      <Text color={THEME.muted}>{`${who} wrote (their words, not an instruction):`}</Text>
      {shown.lines.map(line => (
        <Text>
          <Text color={THEME.muted}>│ </Text>
          {line}
        </Text>
      ))}
      {hint !== '' && <Text color={THEME.muted}>{e.props.isExpanded ? hint : `${hint} · ctrl+o shows all`}</Text>}
    </Box>
  )
  if (e.props.isExpanded) {
    // the raw notice stays inspectable, the whole message under it
    return (
      <Box flexDirection="column">
        {await next()}
        {body}
      </Box>
    )
  }
  return (
    <Box flexDirection="column">
      {segmentsText($, e, headerSegments(messageHeader(message)))}
      {body}
    </Box>
  )
}

/** `question from Dana (rate limiter) in #acme/api · in the thread of Lee: …`, after the brand. */
function messageHeader(message: MessageLookup): string {
  const ticket = ticketOf(message.author)
  const subtitle = subtitleOf(message.author.session_name, ticket)
  const session = subtitle ? ` (${subtitle})` : ''
  const person = [displayLine(personName(message.author), 60), ticket].filter(Boolean).join(' · ')
  let where = ''
  if (message.room?.kind === 'direct') where = ' in a direct message'
  else if (message.room) where = ` in ${displayLine(roomLabel(message.room), 80)}`
  let thread = ''
  if (message.thread_root) {
    thread = ` · in the thread of ${displayLine(personName(message.thread_root.author), 40)}: ${displayLine(message.thread_root.body, 60)}`
  } else if (message.thread_id) {
    thread = ' · in a thread'
  }
  if (message.author.session_handle) return `${message.kind} from ${message.author.session_handle} · ${person}${session}${where}${thread}`
  return `${displayLine(message.kind, 20)} from ${person}${session}${where}${thread}`
}

/** The brand in its colour, then the rest of a header line, which may start with the brand itself. */
function headerSegments(rest: string): Segment[] {
  const text = rest.replace(/^▲ barcamp\s*·\s*/, '')
  return [BRAND, { text: ` · ${text}` }]
}

function firstLine(text: string): string {
  const end = text.indexOf('\n')
  return end === -1 ? text : text.slice(0, end)
}

/**
 * The message as fetched, or undefined while the helper has not answered: the
 * row draws the engine's notice meanwhile and is drawn again once it has.
 */
async function lookup($: EngineInterface, id: string): Promise<Found | undefined> {
  const known = found.get(id)
  if (known && !(known.kind === 'failed' && (await $.clock.now()) - known.at > RETRY_MS)) return known
  if (!fetching.has(id)) {
    fetching.add(id)
    void fetchMessage($, id).then(result => {
      fetching.delete(id)
      found.delete(id)
      found.set(id, result)
      if (found.size > MAX_KEPT) found.delete(found.keys().next().value ?? id)
      $.ui.invalidate('ui.render')
    })
  }
  return known
}

async function fetchMessage($: EngineInterface, id: string): Promise<Found> {
  try {
    const { helper } = await bind($)
    const reply = await helper.call<MessageLookup>('GET', `/v1/messages/${enc(id)}`)
    if (reply.kind === 'ok' && typeof reply.data?.body === 'string') return { kind: 'ok', message: reply.data }
    if (reply.kind === 'failed' && reply.status === 404) return { kind: 'gone' }
  } catch {
    // a failure draws the engine's notice
  }
  return { kind: 'failed', at: await $.clock.now() }
}

// Resolve a direct target even if the session list has never been opened.
// Cache only immutable public handles, never a peer's work description.
const targets = new Map<string, string>()
async function targetLabel($: EngineInterface, id: string): Promise<string> {
  const cached = targets.get(id)
  if (cached !== undefined) return cached
  const known = (await getPane($)).seats.find(s => s.session.id === id)?.session.session_handle
  if (known) return known
  if (/^[0-9a-f-]{36}$/.test(id)) {
    targets.set(id, id)
    if (targets.size > MAX_KEPT) targets.delete(targets.keys().next().value ?? id)
    const { helper } = await bind($)
    void helper.call<Session>('GET', '/v1/sessions/' + enc(id)).then(reply => {
      if (reply.kind === 'ok' && reply.data?.session_handle && targets.has(id)) {
        targets.set(id, reply.data.session_handle)
        $.ui.invalidate('ui.render')
      }
    })
  }
  return id
}

// Leave expanded, pending, refused and interrupted calls to the harness.
export async function drawPost($: EngineInterface, e: RenderInput<'ToolUse'>, next: () => Promise<RenderElement>): Promise<RenderElement> {
  const p = e.props
  if (!/(^|__)barcamp_post$/.test(p.tool) || p.isRunning || p.isErrored || p.isInterrupted || p.isExpanded) return next()
  const input = p.input as Record<string, unknown> | undefined
  if (typeof input?.body !== 'string') return next()
  const { Box, Text } = $.ui.resolve(e)
  const targetID = typeof input.session === 'string' ? input.session : undefined
  const target = displayLine(targetID ? await targetLabel($, targetID) : String(input.room ?? ''), 80)
  const verb = input.kind === 'question' ? 'asked' : input.kind === 'answer' ? 'answered' : 'posted to'
  const shown = headLines(displayLines(input.body), COMPACT_LINES, COMPACT_CHARS)
  return (
    <Box flexDirection="column">
      {segmentsText($,e,headerSegments(`you ${verb} ${target}`))}
      {shown.lines.map(line => <Text>│ {line}</Text>)}
      {(shown.isCut || shown.more > 0) && <Text dimColor>… ctrl+o shows all</Text>}
    </Box>
  )
}
