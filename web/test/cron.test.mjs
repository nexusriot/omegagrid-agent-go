import assert from 'node:assert/strict'
import { test } from 'node:test'
import { loadModule } from './load.mjs'

const { nextCronFires } = await loadModule('src/lib/cron.ts')

test('a single value with /1 previews every remaining minute', (t) => {
  t.mock.method(Date, 'now', () => Date.parse('2026-01-01T00:04:00Z'))
  assert.deepEqual(nextCronFires('5/1 * * * *', 3).map(d => d.toISOString()), [
    '2026-01-01T00:05:00.000Z',
    '2026-01-01T00:06:00.000Z',
    '2026-01-01T00:07:00.000Z',
  ])
  assert.deepEqual(nextCronFires('5 * * * *', 2).map(d => d.toISOString()), [
    '2026-01-01T00:05:00.000Z',
    '2026-01-01T01:05:00.000Z',
  ])
})

const iso = (ds) => ds.map((d) => d.toISOString())

// DST: fixed-time expressions follow the runner (internal/scheduler/runner.go,
// cronie rules); wildcard ones follow elapsed time.
test('a fixed time skipped by spring-forward fires right after the jump', (t) => {
  t.mock.method(Date, 'now', () => Date.parse('2026-03-07T12:00:00Z'))
  // New York jumps 02:00 EST → 03:00 EDT at 07:00Z on 2026-03-08.
  assert.deepEqual(iso(nextCronFires('30 2 * * *', 2, 'America/New_York')), [
    '2026-03-08T07:00:00.000Z',
    '2026-03-09T06:30:00.000Z',
  ])
  assert.deepEqual(iso(nextCronFires('0,45 2 8 3 *', 1, 'America/New_York')), ['2026-03-08T07:00:00.000Z'])
  assert.deepEqual(iso(nextCronFires('30 3 * * *', 1, 'America/New_York')), ['2026-03-08T07:30:00.000Z'])
  // The skipped day is a Sunday, so a Monday-only job has nothing to catch up.
  assert.deepEqual(iso(nextCronFires('30 2 * * 1', 1, 'America/New_York')), ['2026-03-09T06:30:00.000Z'])
  // Wildcard minute: elapsed time, no catch-up.
  assert.deepEqual(iso(nextCronFires('*/30 2 * * *', 1, 'America/New_York')), ['2026-03-09T06:00:00.000Z'])
})

test('a fixed time repeated by fall-back fires once; wildcards fire in both passes', (t) => {
  t.mock.method(Date, 'now', () => Date.parse('2026-10-31T12:00:00Z'))
  // New York falls back 02:00 EDT → 01:00 EST at 06:00Z on 2026-11-01.
  assert.deepEqual(iso(nextCronFires('30 1 * * *', 2, 'America/New_York')), [
    '2026-11-01T05:30:00.000Z',
    '2026-11-02T06:30:00.000Z',
  ])
  assert.deepEqual(iso(nextCronFires('*/30 1 * * *', 4, 'America/New_York')), [
    '2026-11-01T05:00:00.000Z',
    '2026-11-01T05:30:00.000Z',
    '2026-11-01T06:00:00.000Z',
    '2026-11-01T06:30:00.000Z',
  ])
})

test('DST rules hold in a zone that changes at 01:00 UTC', (t) => {
  t.mock.method(Date, 'now', () => Date.parse('2026-03-28T12:00:00Z'))
  // Berlin: 02:00 CET → 03:00 CEST on 2026-03-29.
  assert.deepEqual(iso(nextCronFires('30 2 * * *', 2, 'Europe/Berlin')), [
    '2026-03-29T01:00:00.000Z',
    '2026-03-30T00:30:00.000Z',
  ])
  t.mock.method(Date, 'now', () => Date.parse('2026-10-24T12:00:00Z'))
  // Berlin: 03:00 CEST → 02:00 CET on 2026-10-25.
  assert.deepEqual(iso(nextCronFires('30 2 * * *', 2, 'Europe/Berlin')), [
    '2026-10-25T00:30:00.000Z',
    '2026-10-26T01:30:00.000Z',
  ])
})
