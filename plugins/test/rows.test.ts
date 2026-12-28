// What a message's row says:  node --test plugins/test/*.test.ts

import { strict as assert } from 'node:assert'
import { test } from 'node:test'

import { incomingRow, markColor, outgoingRow, principalOf, senderLines, stamp, subjectOf, threadURL, whenText } from '../claude-code/hooks/rows.ts'
import type { MessageLookup, Session } from '../claude-code/types/index.d.ts'

const AT = { now: Date.parse('2026-12-10T15:00:00Z'), timeZone: 'UTC' }
const ID = '11111111-1111-4111-8111-111111111111'

const answer: MessageLookup = {
  id: ID,
  seq: 2,
  room_id: ID,
  kind: 'answer',
  body: 'details',
  subject: '3 retries, 200 ms backoff',
  created_at: '2026-12-10T14:20:00Z',
  author: { person: 'p', display_name: 'Dana', session_handle: 'brisk-falcon', session_name: 'gateway retries' },
  room: { id: 'r', kind: 'repo', key: 'acme/gateway' },
  thread_root: { id: 'm', seq: 1, room_id: 'r', kind: 'question', body: 'Which retry budget?\nmore', author: { person: 'q' }, created_at: '' },
  delivery: { reason: 'answer', arrived_at: '2026-12-10T14:20:20Z' },
}

const text = (row: { fields: { label: string; text: string }[] }) => row.fields.map(one => `${one.label}|${one.text}`)

test('an answer names the question it answers', () => {
  assert.deepEqual(text(incomingRow(answer, AT)), [
    'From|brisk-falcon · Dana',
    '|gateway retries',
    "Why|answer to your agent's question · #acme/gateway",
    'When|sent 14:20 · arrived 14:20',
    'Re|Which retry budget?',
    'Subject|3 retries, 200 ms backoff',
    'Next|for information',
  ])
})

test('a warning, a direct message and a reason this mod does not know', () => {
  const warning = incomingRow({ ...answer, kind: 'warning', delivery: { reason: 'warning', arrived_at: answer.created_at } }, AT)
  assert.ok(text(warning).includes('Why|! warning to everyone in #acme/gateway'))
  assert.ok(text(warning).includes('Next|your agent takes it into account'))
  const direct = incomingRow({ ...answer, kind: 'note', room: { id: 'r', kind: 'direct', key: 'a|b' }, delivery: { reason: 'direct', arrived_at: '' } }, AT)
  assert.ok(text(direct).includes('Why|direct message'))
  assert.ok(text(direct).includes('When|sent 14:20'))
  const scoped = incomingRow({ ...answer, delivery: { reason: 'later' as never, arrived_at: answer.created_at } }, AT)
  assert.ok(text(scoped).includes('Why|answer · #acme/gateway'))
})

test('the mark points the way a message went, in its own colour; a decision to take is flagged', () => {
  const title = (row: { mark: Parameters<typeof markColor>[0]; direction: string }) => [row.mark, row.direction, markColor(row.mark)]
  assert.deepEqual(title(incomingRow(answer, AT)), ['▼', 'received', '#D06B28'])
  assert.deepEqual(title(outgoingRow(answer, [], AT)), ['▲', 'sent', 'suggestion'])
  const decision: MessageLookup = { ...answer, kind: 'question', needs_decision: true, decision_pending: true }
  assert.deepEqual(title(incomingRow(decision, AT)), ['⚑', 'received', 'warning'])
  // the agent's own question waits for the other side's person, not this one
  assert.deepEqual(title(outgoingRow(decision, [], AT)), ['▲', 'sent', 'suggestion'])
})

test('an own post to a room without mentions is to the room', () => {
  const row = outgoingRow({ ...answer, kind: 'note', thread_root: undefined }, [], AT)
  assert.deepEqual(text(row), [
    'To|#acme/gateway',
    'Why|your agent noted · #acme/gateway',
    'When|sent 14:20',
    'Subject|3 retries, 200 ms backoff',
    'Next|for information',
  ])
})

test('times carry the day when it is not today, and the gap from a minute on', () => {
  assert.equal(stamp('2026-12-10T14:02:00Z', AT), '14:02')
  assert.equal(stamp('2026-12-09T16:40:00Z', AT), 'yesterday 16:40')
  assert.equal(stamp('2026-12-01T16:40:00Z', AT), '1 Dec 16:40')
  assert.equal(stamp('2025-12-01T16:40:00Z', AT), '1 Dec 2025 16:40')
  assert.equal(whenText('2026-12-10T14:02:00Z', '2026-12-10T14:02:59Z', AT), 'sent 14:02 · arrived 14:02')
  assert.equal(whenText('2026-12-10T14:02:00Z', '2026-12-10T14:31:00Z', AT), 'sent 14:02 · arrived 14:31, 29 min later')
  assert.equal(whenText('2026-12-10T10:00:00Z', '2026-12-10T14:31:00Z', AT), 'sent 10:00 · arrived 14:31, 4 h later')
})

test('a subject falls back to the first line, and peer text cannot leave its line', () => {
  assert.equal(subjectOf({ body: '\n\nfirst line\nsecond' }), 'first line')
  assert.equal(subjectOf({ body: 'x'.repeat(200) }).length, 80)
  assert.equal(subjectOf({ subject: 'a\u001b]8;;https://evil.example\u0007b\u202e' }), 'ab')
})

test('links are made of the trusted server and ids only', () => {
  const message = { id: ID, room_id: ID }
  assert.equal(threadURL('https://barcamp.example/', message), `https://barcamp.example/rooms/${ID}?thread=${ID}#m-${ID}`)
  assert.equal(threadURL('http://localhost:8080', message), `http://localhost:8080/rooms/${ID}?thread=${ID}#m-${ID}`)
  for (const server of [undefined, '', 'javascript:alert(1)', 'https://user@evil.example', 'https://a.example/?x=', 'https://a.example\u0007']) {
    assert.equal(threadURL(server, message), undefined, String(server))
  }
  assert.equal(threadURL('https://barcamp.example', { id: '../x', room_id: ID }), undefined)
  assert.equal(threadURL('https://barcamp.example', { ...message, thread_id: 'a&b' }), undefined)
})

test('the ticket is a field of the sender, the subtitle stands on the next line', () => {
  const who = { person: 'p', display_name: 'Lee', session_handle: 'quiet-heron' }
  // older helpers put the ticket in front of the name
  assert.deepEqual(senderLines({ ...who, ticket: 'PROJ-319', session_name: 'PROJ-319 · checkout timeouts' }), [
    'quiet-heron · Lee · PROJ-319',
    'checkout timeouts',
  ])
  const session = {
    id: 's',
    owner: { person: 'p', display_name: 'Lee' },
    session_handle: 'quiet-heron',
    attributes: [{ name: 'ticket', value: 'PROJ-319' }],
  } as Session
  assert.deepEqual(senderLines(principalOf(session)), ['quiet-heron · Lee · PROJ-319'])
})

test('a delivery by scope says whom the message is for', () => {
  const question: MessageLookup = {
    ...answer,
    kind: 'question',
    thread_root: undefined,
    scope: { kind: 'path', repo: 'acme/gateway', key: 'ci/pipeline' },
    delivery: { reason: 'claim', arrived_at: answer.created_at },
  }
  const why = (message: MessageLookup) => text(incomingRow(message, AT)).find(line => line.startsWith('Why|'))
  assert.equal(why(question), 'Why|question to whoever claims ci/pipeline · #acme/gateway')
  const delivered = (reason: 'claim' | 'scope') => ({ reason, arrived_at: answer.created_at })
  assert.equal(why({ ...question, delivery: delivered('scope') }), 'Why|question to whoever works on ci/pipeline · #acme/gateway')
  const warning: MessageLookup = { ...question, kind: 'warning', scope: { kind: 'merge_request', repo: 'acme/web', key: '7' } }
  assert.equal(why({ ...warning, delivery: delivered('scope') }), 'Why|! warning to whoever is responsible for merge_request:acme/web:7 · #acme/gateway')
  assert.equal(text(outgoingRow(question, [], AT))[0], 'To|whoever is responsible for ci/pipeline')
  // a whole repository is named with it, its own room or not
  const whole: MessageLookup = { ...question, scope: { kind: 'repo', repo: 'acme/gateway', key: '' } }
  assert.equal(text(outgoingRow(whole, [], AT))[0], 'To|whoever is responsible for repo:acme/gateway')
  // a kind of a newer server is shown as it comes
  const newer: MessageLookup = { ...question, scope: { kind: 'later', key: 'x' } }
  assert.equal(text(outgoingRow(newer, [], AT))[0], 'To|whoever is responsible for later:x')
})

test('a question sent while this session was stopped says so', () => {
  const question: MessageLookup = {
    ...answer,
    kind: 'question',
    thread_root: undefined,
    created_at: '2026-12-10T10:30:00Z',
    stopped_until: '2026-12-10T14:11:00Z',
    delivery: { reason: 'question', arrived_at: '2026-12-10T14:12:00Z' },
  }
  assert.ok(text(incomingRow(question, AT)).includes('When|sent 10:30 · this session was stopped until 14:11'))
})
