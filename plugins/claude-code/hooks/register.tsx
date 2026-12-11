// Agent Barcamp's mod: the status line under the prompt, the /barcamp pane
// beside the chat, and toasts. It talks only to the helper's socket.

import type { EngineInterface, Register } from 'claude-code'

import type { Tab } from '../types'
import { enrol, join, PANE_ID, poll, refreshPane, setPrivate, statusText, switchTab } from './actions'
import type { Color } from './format'
import { plain, statusSegments } from './format'
import { drawPane } from './pane'
import { getSnapshot } from './session'

const TABS: readonly string[] = ['rooms', 'online', 'memory', 'search']

/** Seconds between pane refreshes while the pane is open. */
const PANE_REFRESH_TICKS = 3

const USAGE = [
  '/barcamp [rooms|online|memory|search]  open the pane',
  '/barcamp status                        print the status line',
  '/barcamp private [on|off]              stop or resume session memory',
  '/barcamp join repo|task <key>          join another room',
  '/barcamp enrol <server URL> [replace]  sign this workstation in',
].join('\n')

const THEME: Record<Color, string> = {
  green: 'success',
  red: 'error',
  yellow: 'warning',
  gray: 'inactive',
}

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
    if (verb === '' || TABS.includes(verb)) {
      return { text: await openPane($, (verb || 'rooms') as Tab), isTextDisplayOnly: true }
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

  on('ui.render', { component: 'StatusLine' }, async ($, e, next) => {
    const engine = await next(e)
    if (e.props.maxRows === 0) return engine
    const { Box, Text } = $.ui.resolve(e)
    const segments = statusSegments(await getSnapshot($), await $.clock.now())
    return (
      <Box flexDirection="column">
        {engine}
        <Text wrap="truncate-end">
          {segments.map(segment => (
            <Text color={segment.color ? THEME[segment.color] : undefined} dimColor={segment.dim}>
              {segment.text}
            </Text>
          ))}
        </Text>
      </Box>
    )
  })
}

async function isPaneOpen($: EngineInterface): Promise<boolean> {
  return (await $.ui.panes()).some(one => one.id === PANE_ID)
}

async function openPane($: EngineInterface, shown: Tab): Promise<string> {
  await poll($)
  await switchTab($, shown)
  const opened = await $.ui.open({ id: PANE_ID, title: 'Agent Barcamp' })
  return opened.isPlaced ? 'Agent Barcamp pane opened.' : await statusText($)
}
