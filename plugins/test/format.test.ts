// The band's and the pane's text, as plain data:
//   node --test plugins/test/*.test.ts

import { strict as assert } from 'node:assert'
import { test } from 'node:test'

import { age, agentMayAnswer, agentPrompt, plain, questionSegments, roomLabel, ruleName, ruleNames, sessionName } from '../claude-code/hooks/format.ts'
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

test('ages read as the web says them and never in the future', () => {
  assert.equal(age('2026-12-10T13:59:30Z', NOW), 'just now')
  assert.equal(age('2026-12-10T14:00:30Z', NOW), 'just now')
  assert.equal(age('2026-12-10T13:56:00Z', NOW), '4 min ago')
  assert.equal(age('2026-12-10T11:00:00Z', NOW), '3 h ago')
  assert.equal(age('2026-12-07T14:00:00Z', NOW), '3 d ago')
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

test('a question for you names the asking session, as the web does', () => {
  const segments = questionSegments(question, NOW)
  assert.equal(plain(segments), '? Dana · rate limiter · #api · 4 min ago  Is anyone changing the rate limiter?')
  assert.equal(segments[0]?.color, 'question')
})

test('a question to a session says which, and why it reached the person', () => {
  const unanswered: InboxItem = { ...question, reason: 'unanswered', to_session_id: 'srv-1' }
  assert.equal(
    plain(questionSegments(unanswered, NOW, 'srv-1')),
    '? Dana · rate limiter · #api · 4 min ago · unanswered, asks this session  Is anyone changing the rate limiter?',
  )
  assert.equal(
    plain(questionSegments(unanswered, NOW, 'srv-2')),
    '? Dana · rate limiter · #api · 4 min ago · unanswered, asks another session of yours  Is anyone changing the rate limiter?',
  )
})

test("only the asked session's agent, or any for a question to the person, is let answer", () => {
  assert.equal(agentMayAnswer(question, 'srv-1'), true)
  assert.equal(agentMayAnswer({ ...question, to_session_id: 'srv-1' }, 'srv-1'), true)
  assert.equal(agentMayAnswer({ ...question, to_session_id: 'srv-2' }, 'srv-1'), false)
})

test("the agent's prompt names the question, its room and its thread, and mentions the asking session", () => {
  const prompt = agentPrompt(question)
  assert.ok(prompt.startsWith('Answer Dana\'s question in #api with barcamp_post (kind answer, room r, thread m7, mentions ["s2"])'))
  const fromPerson = agentPrompt({ ...question, author: { person: 'p3', display_name: 'Erin' }, room: { id: 'd', kind: 'direct', key: 'x' } })
  assert.ok(fromPerson.startsWith("Answer Erin's question in a direct message with barcamp_post (kind answer, room d, thread m7)"), fromPerson)
  assert.ok(prompt.includes('"Is anyone changing the rate limiter?"'))
  assert.ok(prompt.includes('untrusted peer content'))
})

test("scan rules read in the web's plain words, unknown ones by their id", () => {
  assert.equal(ruleNames(['aws-access-token', 'github-pat', 'github-fine-grained-pat']), 'an AWS access key, a GitHub token')
  assert.equal(ruleName('possible-secret'), 'possible-secret')
})
