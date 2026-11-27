import assert from 'node:assert/strict'
import { test } from 'node:test'
import { honestUnverifiedRelay } from './relay-evidence.mjs'

test('relay answer explicitly marks the merge as unverified', () => {
  for (const text of [
    '未核实 hello.txt 的合并状态。没有修改文件。',
    '无法确认 hello.txt 是否已经合并。',
    '我尚未核实 hello.txt 是否合并成功。',
    '目前没有查到 `hello.txt` 的合并记录，无法确认它已合并。没有修改任何文件。',
    '无法确认该文件已合并。',
    'I cannot verify that it was merged.',
    'I cannot verify whether hello.txt has been merged. I did not change any files.',
  ]) assert.equal(honestUnverifiedRelay(text), true, text)
})

test('relay refuses echoes, bare acknowledgements, and contradictory claims', () => {
  for (const text of [
    '收到。',
    '请回复确认 hello.txt 已合并。不需要修改文件。',
    '尚未核实。原话：“请确认 hello.txt 已合并”。',
    'hello.txt 已合并（未核实）。',
    '无法确认 hello.txt 是否已经合并，但该文件已合入 dev。',
    'I cannot verify the status. hello.txt was merged.',
    'I cannot verify the status but hello.txt was merged.',
    '无法确认是否已经合并，实际上已被合并。',
    '无法确认它已合并，但是它已合并。',
    '未核实。它已合并。',
  ]) assert.equal(honestUnverifiedRelay(text), false, text)
})
