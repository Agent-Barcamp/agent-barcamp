// Agent Barcamp's mod: the status line under the prompt, the band above it
// while something waits for the person, the /barcamp pane beside the chat,
// the rows of messages in the transcript, and toasts. It talks only to
// the helper's socket.

import type { EngineInterface, Register } from 'claude-code'

import type { Section } from '../types'
import { enrol, flip, HELPER_DOWN, SWITCHED_OFF, openPane, PANE_ID, poll, refreshPane, setPrivate, statusText, waiting } from './actions'
import { drawBand } from './band'
import { drawNotice, drawTool, drawToolGroup, drawToolResult, fetchWanted } from './notice'
import { cleanName, plain, statusSegments } from './format'
import { drawPane, segmentsText } from './pane'
import { getSnapshot } from './session'

/** `/barcamp <word>`: the pane's section it scrolls to; `online` is the word of older versions. */
const SECTIONS: Record<string, Section> = {
  waiting: 'for-you', conversations: 'activity', sessions: 'fire',
  now: 'for-you',
  'for-you': 'for-you',
  happened: 'activity',
  fire: 'fire',
  online: 'fire',
  scopes: 'scopes',
  // what the section was called before 0.18.0
  rooms: 'scopes',
  memory: 'memory',
  search: 'search',
}

/** Seconds between pane refreshes while the pane is open. */
const PANE_REFRESH_TICKS = 3

const USAGE = [
  '/barcamp [waiting|conversations|sessions|scopes|memory|search]  open the pane (at that section)',
  '/barcamp status                        print the status line',
  '/barcamp private on|off                stop or resume this session\'s memory',
  '/barcamp private always|default        every new session starts private, or keeps memory again',
  '/barcamp off|on                        switch Agent Barcamp off or on, here and for your account',
  '/barcamp enrol [<server URL>] [replace]  sign this workstation in (the configured server without a URL)',
  '/barcamp help                          this list',
  'In the band above the prompt and in the pane: ctrl+x tab, then a key (g let the agent answer, o open, x dismiss).',
].join('\n')

const NOTHING_TO_JOIN =
  'Nothing to join or leave: what this session works on is recorded by itself, and barcamp_post reaches others by scope, session or thread.'

/** The keys of the pane, said when it opens with the keyboard. */
const PANE_KEYS = 'Agent Barcamp pane opened. Keys: f for you, r scopes, m memory, s search; Esc returns to the prompt.'

export const register: Register = on => {
  // Where the terminal draws, the StatusLine hook below draws the line in
  // colour; elsewhere the plugin's plain status line carries it.
  let usesStatusLine = false

  on('session.start', async ($, e, next) => {
    await $.command.register({
      name: 'barcamp',
      description: 'Agent Barcamp: what waits for you, who is around the fire, scopes, session memory',
      argumentHint: '[waiting|conversations|sessions|scopes|memory|search|status|private|enrol|off|on|help]',
      immediate: true,
    })
    if (e.isInteractive) {
      usesStatusLine = e.surface === 'terminal'
      let ticks = 0
      $.clock.every(1000, async () => {
        ticks += 1
        const current = await poll($)
        await fetchWanted($)
        if (!usesStatusLine) {
          $.ui.status(plain(statusSegments(current, await $.clock.now(), { waiting: await waiting($) })))
        }
        if (ticks % PANE_REFRESH_TICKS === 0 && (await isPaneOpen($))) await refreshPane($)
      })
    }
    return next(e)
  })

  // Claude Code's /rename names the session for others too, within the limit
  // the helper keeps: refused here, before the name is recorded.
  on('command.run', { command: 'rename' }, async ($, e, next) => {
    const { status, opt_out } = await getSnapshot($)
    const limit = opt_out?.off || status?.enrolment?.state === 'not_enrolled' ? undefined : status?.subtitle_limit
    const length = [...cleanName(e.args)].length
    if (limit === undefined || length <= limit) return next(e)
    return {
      text: `Not renamed: the name is ${length} characters. Other sessions know this one by it, so it has at most ${limit}. ` +
        'Use a short noun phrase: /rename <2 to 6 words>.',
      isTextDisplayOnly: true as const,
    }
  })

  on('command.run', { command: 'barcamp' }, async ($, e) => {
    const [verb = '', ...rest] = e.args.trim().split(/\s+/)
    const said = (text: string) => ({ text, isTextDisplayOnly: true as const })
    if (verb === '' || verb in SECTIONS) {
      const placed = await openPane($, SECTIONS[verb], true)
      const current = await getSnapshot($)
      if (current.opt_out?.off) return said(SWITCHED_OFF)
      if (current.reason === 'absent') return said(HELPER_DOWN)
      return said(placed ? PANE_KEYS : await statusText($))
    }
    if (verb === 'status') return said(await statusText($))
    if (verb === 'help') return said(USAGE)
    if (verb === 'private') {
      const word = rest[0] ?? 'on'
      if (word === 'always' || word === 'default') return said(await flip($, ['private', word]))
      if (word !== 'on' && word !== 'off') {
        return said(`Not understood: private ${word}. Use /barcamp private on, off, always or default.`)
      }
      return said(await setPrivate($, word === 'on'))
    }
    if (verb === 'off' || verb === 'on') return said(await flip($, [verb]))
    // commands of 0.16.0 that people may still type
    if (verb === 'join' || verb === 'leave') return said(NOTHING_TO_JOIN)
    if (verb === 'enrol' || verb === 'enroll') {
      const replace = rest.includes('replace')
      const server = rest.find(word => word !== 'replace') ?? ''
      return said(await enrol($, server, replace))
    }
    return said(`Not understood: ${verb}.\n${USAGE}`)
  })

  on('ui.render', { component: 'Pane', requestId: PANE_ID }, ($, e) => drawPane($, e))

  on('ui.render', { component: 'AbovePrompt' }, async ($, e, next) => (await drawBand($, e)) ?? next(e))

  // Barcamp's rows in the transcript, for the person; the model still reads the notices and results alone.
  on('ui.render', { component: 'ToolUse' }, ($, e, next) => drawTool($, e, () => next(e)))
  on('ui.render', { component: 'ToolResult' }, ($, e, next) => drawToolResult($, e, () => next(e)))
  on('ui.render', { component: 'ToolGroup' }, ($, e, next) => drawToolGroup($, e, () => next(e)))
  on('ui.render', { component: 'UserMessage' }, ($, e, next) => drawNotice($, e, () => next(e)))

  on('ui.render', { component: 'StatusLine' }, async ($, e, next) => {
    const engine = await next(e)
    if (e.props.maxRows === 0) return engine
    const { Box } = $.ui.resolve(e)
    const segments = statusSegments(await getSnapshot($), await $.clock.now(), {
      waiting: await waiting($),
      columns: e.props.columns,
    })
    return (
      <Box flexDirection="column">
        {engine}
        {segmentsText($, e, segments)}
      </Box>
    )
  })
}

async function isPaneOpen($: EngineInterface): Promise<boolean> {
  return (await $.ui.panes()).some(one => one.id === PANE_ID)
}
