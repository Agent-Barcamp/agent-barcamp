// The band above the prompt: a question for the person, the newest unless n
// and p stepped to another, else a held turn, with what the person can do
// about it. It shows only while something
// waits for them, or for a while after a dismissal, to undo it.

import type { EngineInterface, RenderInput } from 'claude-code'

import type { DismissedItem, InboxItem } from '../types'
import {
  deleteHeld,
  dismiss,
  heldTurnName,
  letAgentAnswer,
  openInWeb,
  openPane,
  openThread,
  releaseHeld,
  restore,
  stepQuestion,
  tellDecision,
} from './actions'
import type { Segment } from './format'
import { agentMayAnswer, decisionLine, PHRASES, questionAt, questionSegments, ruleNames, THEME } from './format'
import { getDismissed, getInbox, getSelected, getSnapshot } from './session'

/** How to reach the band's keys from the prompt. */
const FOCUS_HINT = 'ctrl+x tab to act'

/** The band's tree, or undefined while nothing waits for the person. */
export async function drawBand($: EngineInterface, e: RenderInput<'AbovePrompt'>) {
  if (e.props.hasSurvey) return undefined
  // read first: every poll stores a snapshot, which redraws the band, so an
  // offer to undo goes when its time is up
  const status = (await getSnapshot($)).status
  const undo = await undoable($)
  if (undo !== null) return drawUndo($, e, undo)
  if ((status?.for_you ?? 0) === 0) return undefined
  const mine = status?.session_id ?? ''
  const { items } = await getInbox($)
  const question = questionAt(items, await getSelected($))
  const held = items.find(item => item.type === 'held_turn')
  if (question.item?.needs_decision) return drawDecision($, e, { ...question, item: question.item }, items.length - 1)
  if (question.item !== undefined) return drawQuestion($, e, { ...question, item: question.item }, items.length - 1, mine)
  if (held !== undefined) return drawHeld($, e, held, items.length - 1, mine)
  return undefined
}

/** The dismissal the band still offers to undo, or null; the poll clears it once its time is up. */
async function undoable($: EngineInterface): Promise<DismissedItem | null> {
  const dismissed = await getDismissed($)
  return dismissed !== null && (await $.clock.now()) < dismissed.until ? dismissed : null
}

/** `+2 more`, a button that opens For you, where every item has its keys. */
function more($: EngineInterface, e: RenderInput<'AbovePrompt'>, count: number) {
  const { Button } = $.ui.resolve(e)
  if (count <= 0) return null
  return <Button key="more" plain hotkey="f" label={`+${count} more`} onPress={() => openPane($, 'for-you', true)} />
}

/** `n: next  p: previous  2 of 3` while more than one question waits. */
function stepper($: EngineInterface, e: RenderInput<'AbovePrompt'>, index: number, count: number) {
  const { Button, Text } = $.ui.resolve(e)
  if (count <= 1) return null
  return [
    <Button key="next" plain hotkey="n" label="next" onPress={() => stepQuestion($, 1)} />,
    <Button key="previous" plain hotkey="p" label="previous" onPress={() => stepQuestion($, -1)} />,
    <Text color={THEME.muted}>{`${index + 1} of ${count}`}</Text>,
  ]
}

async function drawQuestion(
  $: EngineInterface,
  e: RenderInput<'AbovePrompt'>,
  { item, index, count }: { item: InboxItem; index: number; count: number },
  others: number,
  mine: string,
) {
  const { Box, Button, Text } = $.ui.resolve(e)
  const now = await $.clock.now()
  const line: Segment[] = questionSegments(item, now, mine)
  return (
    <Box flexDirection="column">
      <Text maxLines={2}>
        {line.map(segment => (
          <Text color={segment.color ? THEME[segment.color] : undefined} weight={segment.bold ? 'bold' : undefined}>
            {segment.text}
          </Text>
        ))}
      </Text>
      <Box flexDirection="row" gap={2} flexWrap="wrap">
          {agentMayAnswer(item, mine) && (
            <Button key="agent" plain hotkey="g" label="let the agent answer" onPress={() => letAgentAnswer($, item)} />
          )}
          <Button key="open" plain hotkey="o" label="open" onPress={() => openThread($, item)} />
          <Button key="dismiss" plain hotkey="x" label={PHRASES.putAside.toLowerCase()} onPress={() => dismiss($, item)} />
          {stepper($, e, index, count)}
          {more($, e, others)}
          <Text color={THEME.muted}>{FOCUS_HINT}</Text>
      </Box>
    </Box>
  )
}

/** A question only the person can decide: no putting it aside, it waits until answered. */
async function drawDecision(
  $: EngineInterface,
  e: RenderInput<'AbovePrompt'>,
  { item, index, count }: { item: InboxItem; index: number; count: number },
  others: number,
) {
  const { Box, Button, Text } = $.ui.resolve(e)
  return (
    <Box flexDirection="column">
      <Text color={THEME.attention} maxLines={2}>{decisionLine(item, await $.clock.now())}</Text>
      <Box flexDirection="row" gap={2} flexWrap="wrap">
        <Button key="decide" plain hotkey="g" label="tell the agent your answer" onPress={() => tellDecision($, item)} />
        <Button key="web" plain hotkey="o" label="open in web UI" onPress={() => openInWeb($, item)} />
        {stepper($, e, index, count)}
        {more($, e, others)}
        <Text color={THEME.muted}>{FOCUS_HINT}</Text>
      </Box>
    </Box>
  )
}

/** A held turn, named by its session and what the scan found, released or deleted in place. */
function drawHeld($: EngineInterface, e: RenderInput<'AbovePrompt'>, item: InboxItem, others: number, mine: string) {
  const { Box, Button, Text } = $.ui.resolve(e)
  const found = item.rules?.length ? `: ${ruleNames(item.rules)}` : ''
  return (
    <Box flexDirection="column">
      <Text color={THEME.attention} maxLines={2}>{`⚠ ${capital(heldTurnName(item, mine))} is held for review${found}. Only you see it.`}</Text>
      <Box flexDirection="row" gap={2} flexWrap="wrap">
        <Button key="release" plain hotkey="r" label="release" onPress={() => releaseHeld($, item)} />
        <Button key="delete" plain hotkey="d" label="delete" onPress={() => deleteHeld($, item)} />
        {more($, e, others)}
        <Text color={THEME.muted}>{FOCUS_HINT}</Text>
      </Box>
    </Box>
  )
}

/** Right after a dismissal: what went, and the key that brings it back. */
function drawUndo($: EngineInterface, e: RenderInput<'AbovePrompt'>, dismissed: DismissedItem) {
  const { Box, Button, Text } = $.ui.resolve(e)
  return (
    <Box flexDirection="row" gap={2}>
      <Text color={THEME.muted} wrap="truncate-end">{PHRASES.putAsideDone}</Text>
      <Button key="undo" plain hotkey="u" label="undo" onPress={() => restore($, dismissed.item)} />
      <Text color={THEME.muted}>{FOCUS_HINT}</Text>
    </Box>
  )
}

function capital(text: string): string {
  return text.charAt(0).toUpperCase() + text.slice(1)
}
