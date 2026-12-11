// The band's and the pane's text, as plain data:
//   node --test plugins/test/*.test.ts

import { strict as assert } from 'node:assert'
import { test } from 'node:test'

import { age, agentPrompt, plain, questionSegments, roomLabel, sessionName } from '../claude-code/hooks/format.ts'
import type { InboxItem } from '../claude-code/types/index.d.ts'

const NOW = Date.parse('2026-12-10T14:00:00Z')

const question: InboxItem = {
  id: 'm7',
  type: 'question',
  created_at: '2026-12-10T13:56:00Z',
  room: { id: 'r', kind: 'repo', key: 'acme/api' },
  thread_id: 'm7',
  author: { person: 'p2', display_name: 'Dana', session_id: 's2', session_name: 'rate limiter' },
  body: 'Is anyone changing the rate limiter?',
}

test('ages read short and never in the future', () => {
  assert.equal(age('2026-12-10T13:59:30Z', NOW), 'now')
  assert.equal(age('2026-12-10T14:00:30Z', NOW), 'now')
  assert.equal(age('2026-12-10T13:56:00Z', NOW), '4 min')
  assert.equal(age('2026-12-10T11:00:00Z', NOW), '3 h')
  assert.equal(age('2026-12-07T14:00:00Z', NOW), '3 d')
  assert.equal(age('not a time', NOW), '')
})

test('rooms read as the status line names them; a direct room as such', () => {
  assert.equal(roomLabel({ id: 'r', kind: 'repo', key: 'acme/api' }), '#api')
  assert.equal(roomLabel({ id: 't', kind: 'task', key: 'PROJ-7' }), '#PROJ-7')
  assert.equal(roomLabel({ id: 'd', kind: 'direct', key: 's1|s2' }), 'direct message')
  assert.equal(roomLabel(undefined), '')
})

test('a session is named by what it works on, else its branch, else a short id', () => {
  const base = { id: 'abcdef0123456789', owner: { person: 'p' }, harness: 'codex', state: 'idle' } as const
  assert.equal(sessionName({ ...base, session_name: 'search ranking' }), 'search ranking')
  assert.equal(
    sessionName({ ...base, attributes: [{ name: 'branch', value: 'feat/x' }, { name: 'working_on', value: 'login' }] }),
    'login',
  )
  assert.equal(sessionName({ ...base, attributes: [{ name: 'branch', value: 'feat/x' }] }), 'feat/x')
  assert.equal(sessionName(base), 'abcdef01')
})

test('a question for you reads as the contract shows it', () => {
  const segments = questionSegments(question, NOW)
  assert.equal(plain(segments), '? Dana · #api · 4 min  Is anyone changing the rate limiter?')
  assert.equal(segments[0]?.color, 'question')
})

test("the agent's prompt names the question, its room and its thread", () => {
  const prompt = agentPrompt(question)
  assert.ok(prompt.startsWith("Answer Dana's question in #api with barcamp_post (kind answer, room r, thread m7)"))
  assert.ok(prompt.includes('"Is anyone changing the rate limiter?"'))
  assert.ok(prompt.includes('untrusted peer content'))
})
