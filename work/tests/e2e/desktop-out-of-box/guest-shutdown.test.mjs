import assert from 'node:assert/strict'
import { test } from 'node:test'
import { hubRuntimeHome, runtimeProcesses } from './guest-shutdown.mjs'

test('mirrors the Hub runtime key, not the separate Desktop sandbox key', () => {
  assert.equal(hubRuntimeHome('/private/tmp/short', 501), '/private/tmp/short/vm')
  assert.match(hubRuntimeHome('/private/tmp/' + '中'.repeat(20), 501), /^\/private\/tmp\/sous-vm-501-[0-9a-f]{10}$/)
})

test('requires an exact runtime subtree and configured executable together', () => {
  const root = '/private/tmp/own', exe = '/path with spaces/msb'
  const record = (pid, path, executable = exe, fd = '4') => [`p${pid}`, '\nftxt', `n${executable}`, `\nf${fd}`, `n${path}`, ''].join('\0')
  const dump = record(101, `${root}/sandboxes/disk`) + '\n' + record(102, `${root}-other/sandboxes/disk`) + '\n' +
    record(103, `${root}/sandboxes/disk`, '/elsewhere/msb') + '\n' + record(104, `${root}/run/current`, exe, 'cwd')
  assert.deepEqual(runtimeProcesses(dump, root, new Set([exe])), [[101, exe]])
})
