import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import test from 'node:test'
import { requestEvidence, trackUpstream, upstreamEvidence } from './upstream-evidence.mjs'

test('account once for headers or close before headers across competing terminal events', () => {
  const summary = upstreamEvidence()
  const answered = trackUpstream(summary)
  assert.equal(answered.status(200), 200)
  answered.noStatus('downstream_cancelled')
  const cancelled = trackUpstream(summary)
  cancelled.noStatus('downstream_cancelled')
  cancelled.noStatus('request_error')
  assert.equal(cancelled.status(200), null)
  const timeout = trackUpstream(summary)
  timeout.noStatus('request_timeout')
  const stopped = trackUpstream(summary)
  stopped.noStatus('upstream_stopped')
  const unavailable = trackUpstream(summary)
  assert.equal(unavailable.status(502), 502)
  unavailable.noStatus('upstream_stopped')
  assert.deepEqual(summary.status, { 200: 1, 502: 1 })
  assert.deepEqual(summary.without_status, { downstream_cancelled: 1, request_timeout: 1, upstream_stopped: 1 })
})

test('records exact byte count and digest without storing instructions, values, or arbitrary tool names', () => {
  const capture = requestEvidence()
  const body = Buffer.from(JSON.stringify({ input: '私有正文', tools: [{ name: 'delegate' }, { name: 'private-user-value' }] }))
  capture.push(body.subarray(0, 14))
  capture.push(body.subarray(14))
  const metadata = capture.finish(true)
  assert.deepEqual(metadata, { body_bytes: body.length, body_sha256: createHash('sha256').update(body).digest('hex'),
    complete: true, tool_list_available: true, tools: ['delegate'], other_tools: 1 })
  assert.equal(capture.finish(false), null)
})

test('partial and oversized bodies never get parsed but still produce honest metadata', () => {
  const body = Buffer.from('{"tools":[{"name":"delegate"}]}')
  for (const [limit, complete] of [[1000, false], [8, true]]) {
    const capture = requestEvidence(limit)
    capture.push(body)
    const metadata = capture.finish(complete)
    assert.deepEqual(metadata, { body_bytes: body.length, body_sha256: createHash('sha256').update(body).digest('hex'),
      complete, tool_list_available: false })
  }
})
