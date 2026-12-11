// Runs the mod's status line formatter against the shared cases:
//   node --test plugins/test/*.test.ts
// Node 23.6 or newer runs the TypeScript as is.

import { strict as assert } from 'node:assert'
import { readFileSync } from 'node:fs'
import { test } from 'node:test'

import {
  attributeText,
  countdown,
  paneHeader,
  plain,
  statusSegments,
} from '../claude-code/hooks/format.ts'

type Case = {
  name: string
  time_zone: string
  now: number
  snapshot: Parameters<typeof statusSegments>[0]
  line: string
  head_color: string
  memory_color: string
}

const { cases } = JSON.parse(
  readFileSync(new URL('../testdata/statusline.json', import.meta.url), 'utf8'),
) as { cases: Case[] }

for (const one of cases) {
  test(one.name, () => {
    const segments = statusSegments(one.snapshot, one.now, { timeZone: one.time_zone })
    assert.equal(plain(segments), one.line)
    assert.equal(segments[0]?.color ?? '', one.head_color)
    // the memory part follows its label, as the helper's MemoryColor reads it
    const label = segments.at(-2)?.text === '  memory '
    assert.equal(label ? (segments.at(-1)?.color ?? '') : '', one.memory_color)
  })
}

test('attributes render in their configured order with their labels', () => {
  assert.equal(
    attributeText([
      { name: 'branch', label: 'Branch', value: 'feat/x' },
      { name: 'team', value: 'payments' },
    ]),
    'Branch: feat/x · team: payments',
  )
  assert.equal(attributeText(undefined), '')
})

test('countdown never goes below zero', () => {
  assert.equal(countdown(-4), '0:00')
  assert.equal(countdown(61), '1:01')
})

const connected = (online: number) =>
  ({
    reason: 'ok',
    at: 0,
    status: {
      connected: true,
      online,
      rooms: [
        { id: 'r', kind: 'repo', key: 'acme/api', online },
        { id: 'g', kind: 'general', key: 'general', online: 1 },
      ],
    },
  }) as const

test('the pane header names the open room and who is around its fire', () => {
  assert.equal(plain(paneHeader(connected(3), 'r')), '▲ Agent Barcamp  #api · 3 around the fire')
  assert.equal(plain(paneHeader(connected(3), 'g')), '▲ Agent Barcamp  #general · alone so far')
  assert.equal(plain(paneHeader(connected(3), '')), '▲ Agent Barcamp  #api · 3 around the fire')
  assert.equal(paneHeader(connected(3), 'r')[0]?.color, 'brand')
})

test('the pane header puts the fire out with the reason', () => {
  assert.equal(plain(paneHeader({ reason: 'absent', at: 0, status: null }, '')), '△ Agent Barcamp  helper not running')
  const off = paneHeader({ reason: 'ok', at: 0, status: { connected: false } }, '')
  assert.equal(plain(off), '△ Agent Barcamp  disconnected, retrying')
  assert.equal(off[1]?.color, 'error')
  assert.equal(
    plain(paneHeader({ reason: 'ok', at: 0, status: { connected: true, rooms: [] } }, '')),
    '▲ Agent Barcamp  no rooms yet',
  )
})
