// Agent Barcamp's mod: the status line under the prompt, the band above it
// while something waits for the person, the /barcamp pane beside the chat,
// and toasts. It talks only to the helper's socket.

import type { EngineInterface, Register } from 'claude-code'

import type { Section } from '../types'
import { enrol, join, openPane, PANE_ID, poll, refreshPane, setPrivate, statusText } from './actions'
import { drawBand } from './band'
import { plain, statusSegments } from './format'
import { drawPane, segmentsText } from './pane'
import { getSnapshot } from './session'

/** `/barcamp <word>`: the pane's section it scrolls to. */
const SECTIONS: Record<string, Section> = { rooms: 'rooms', online: 'fire', memory: 'memory', search: 'search' }

/** Seconds between pane refreshes while the pane is open. */
const PANE_REFRESH_TICKS = 3

const USAGE = [
  '/barcamp [rooms|online|memory|search]  open the pane (at that section)',
  '/barcamp status                        print the status line',
  '/barcamp private [on|off]              stop or resume session memory',
  '/barcamp join repo|task <key>          join another room',
  '/barcamp enrol <server URL> [replace]  sign this workstation in',
].join('\n')

export const register: Register = on => {
  // Where the terminal draws, the StatusLine hook below draws the line in
  // colour; elsewhere the plugin's plain status line carries it.
  let usesStatusLine = false

  on('session.start', async ($, e, next) => {
    await $.command.register({
      name: 'barcamp',
      description: 'Agent Barcamp: rooms, who is online, session memory',
      argumentHint: '[rooms|online|memory|search|status|private|join|enrol]',
      immediate: true,
    })
    if (e.isInteractive) {
      usesStatusLine = e.surface === 'terminal'
      let ticks = 0
      $.clock.every(1000, async () => {
        ticks += 1
        const current = await poll($)
        if (!usesStatusLine) $.ui.status(plain(statusSegments(current, await $.clock.now())))
        if (ticks % PANE_REFRESH_TICKS === 0 && (await isPaneOpen($))) await refreshPane($)
      })
    }
    return next(e)
  })

  on('command.run', { command: 'barcamp' }, async ($, e) => {
    const [verb = '', ...rest] = e.args.trim().split(/\s+/)
    if (verb === '' || verb in SECTIONS) {
      const placed = await openPane($, SECTIONS[verb])
      return { text: placed ? 'Agent Barcamp pane opened.' : await statusText($), isTextDisplayOnly: true }
    }
    if (verb === 'status') return { text: await statusText($), isTextDisplayOnly: true }
    if (verb === 'private') {
      const isPrivate = rest[0] !== 'off'
      return { text: await setPrivate($, isPrivate), isTextDisplayOnly: true }
    }
    if (verb === 'join') {
      return { text: await join($, rest[0] ?? '', rest.slice(1).join(' ')), isTextDisplayOnly: true }
    }
    if (verb === 'enrol' || verb === 'enroll') {
      return { text: await enrol($, rest[0] ?? '', rest[1] === 'replace'), isTextDisplayOnly: true }
    }
    return { text: USAGE, isTextDisplayOnly: true }
  })

  on('ui.render', { component: 'Pane', requestId: PANE_ID }, ($, e) => drawPane($, e))

  on('ui.render', { component: 'AbovePrompt' }, async ($, e, next) => (await drawBand($, e)) ?? next(e))

  on('ui.render', { component: 'StatusLine' }, async ($, e, next) => {
    const engine = await next(e)
    if (e.props.maxRows === 0) return engine
    const { Box } = $.ui.resolve(e)
    const segments = statusSegments(await getSnapshot($), await $.clock.now())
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
