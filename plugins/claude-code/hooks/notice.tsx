// The transcript row of a wake notice, drawn for the person. The notice the
// model reads names a peer's message without its text (internal/agent/framing.go);
// this drawing fetches the text from the helper and shows it in the row, as
// the peer's words. Only the drawing changes: the stored message, and what
// the model reads, stay the notice.

import type { EngineInterface, RenderElement, RenderInput } from 'claude-code'

import type { MessageLookup } from '../types'
import type { Segment } from './format'
import { displayLine, displayLines, headLines, noticeTag, personName, roomLabel, THEME } from './format'
import { enc } from './helper'
import { segmentsText } from './pane'
import { bind } from './session'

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
  const session = message.author.session_name ? ` (${displayLine(message.author.session_name, 40)})` : ''
  let where = ''
  if (message.room?.kind === 'direct') where = ' in a direct message'
  else if (message.room) where = ` in ${displayLine(roomLabel(message.room), 80)}`
  let thread = ''
  if (message.thread_root) {
    thread = ` · in the thread of ${displayLine(personName(message.thread_root.author), 40)}: ${displayLine(message.thread_root.body, 60)}`
  } else if (message.thread_id) {
    thread = ' · in a thread'
  }
  return `${displayLine(message.kind, 20)} from ${displayLine(personName(message.author), 60)}${session}${where}${thread}`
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
