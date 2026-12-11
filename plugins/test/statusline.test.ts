// Runs the mod's status line formatter against the shared cases:
//   node --test plugins/test/*.test.ts
// Node 23.6 or newer runs the TypeScript as is.

import { strict as assert } from 'node:assert'
import { readFileSync } from 'node:fs'
import { test } from 'node:test'

import { attributeText, countdown, memorySegment, plain, statusSegments } from '../claude-code/hooks/format.ts'

type Case = {
  name: string
  time_zone: string
  now: number
  snapshot: Parameters<typeof statusSegments>[0]
  line: string
  memory_color: string
}

const { cases } = JSON.parse(
  readFileSync(new URL('../testdata/statusline.json', import.meta.url), 'utf8'),
) as { cases: Case[] }

for (const one of cases) {
  test(one.name, () => {
    const segments = statusSegments(one.snapshot, one.now, { timeZone: one.time_zone })
    assert.equal(plain(segments), one.line)
    const memory = one.snapshot.status
      ? memorySegment(one.snapshot.status.memory, {
          timeZone: one.time_zone,
          elapsedSeconds: (one.now - one.snapshot.at) / 1000,
        })
      : undefined
    assert.equal(memory?.color ?? '', one.memory_color)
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
