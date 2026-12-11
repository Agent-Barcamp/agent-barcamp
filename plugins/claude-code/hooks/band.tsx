// The band above the prompt: the newest question for the person, else a held
// turn, with what the person can do about it. It shows only while something
// waits for them.

import type { EngineInterface, RenderInput } from 'claude-code'

import type { InboxItem } from '../types'
import { answer, dismiss, focus, letAgentAnswer, openPane, openThread } from './actions'
import type { Segment } from './format'
import { personName, questionSegments, THEME } from './format'
import { segmentsText } from './pane'
import { getAnswering, getInbox, getSnapshot, setAnswering } from './session'

/** The band's own answer field. */
const ANSWER_FIELD = 'answer-text'

/** The band's tree, or undefined while nothing waits for the person. */
export async function drawBand($: EngineInterface, e: RenderInput<'AbovePrompt'>) {
  if (e.props.hasSurvey) return undefined
  if (((await getSnapshot($)).status?.for_you ?? 0) === 0) return undefined
  const { items } = await getInbox($)
  const question = items.find(item => item.type === 'question')
  const held = items.find(item => item.type === 'held_turn')
  if (question !== undefined) return drawQuestion($, e, question, items.length - 1)
  if (held !== undefined) return drawHeld($, e, held)
  return undefined
}

async function drawQuestion($: EngineInterface, e: RenderInput<'AbovePrompt'>, item: InboxItem, more: number) {
  const { Box, Button, Input, Text } = $.ui.resolve(e)
  const now = await $.clock.now()
  const line: Segment[] = [...questionSegments(item, now), ...(more > 0 ? [{ text: `  +${more} more`, color: 'muted' } as const] : [])]
  const isAnswering = (await getAnswering($)) === item.id
  return (
    <Box flexDirection="column">
      {segmentsText($, e, line)}
      {isAnswering ? (
        <Box flexDirection="row" gap={1}>
          <Input
            key={ANSWER_FIELD}
            placeholder={`Answer ${personName(item.author)} as yourself`}
            submitLabel="send"
            autoFocus
            onSubmit={body => answer($, item, body)}
          />
          <Button key="cancel" plain label="cancel" onPress={() => setAnswering($, '')} />
        </Box>
      ) : (
        <Box flexDirection="row" gap={2}>
          <Button
            key="answer"
            plain
            hotkey="a"
            label="answer"
            onPress={async () => {
              await setAnswering($, item.id)
              await focus($, e.requestId, ANSWER_FIELD)
            }}
          />
          <Button key="agent" plain hotkey="g" label="let the agent answer" onPress={() => letAgentAnswer($, item)} />
          <Button key="open" plain hotkey="o" label="open" onPress={() => openThread($, item)} />
          <Button key="later" plain hotkey="x" label="later" onPress={() => dismiss($, item)} />
          <Text color={THEME.muted}>ctrl+x tab</Text>
        </Box>
      )}
    </Box>
  )
}

function drawHeld($: EngineInterface, e: RenderInput<'AbovePrompt'>, item: InboxItem) {
  const { Box, Button, Text } = $.ui.resolve(e)
  return (
    <Box flexDirection="row" gap={2}>
      <Text color={THEME.attention}>⚠ A turn is held for review</Text>
      <Button key="review" plain hotkey="r" label="review" onPress={() => openPane($, 'memory', true)} />
      <Button key="later" plain hotkey="x" label="later" onPress={() => dismiss($, item)} />
      <Text color={THEME.muted}>ctrl+x tab</Text>
    </Box>
  )
}
