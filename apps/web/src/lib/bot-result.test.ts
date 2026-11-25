import { describe, expect, it } from 'vitest'
import { diffLines } from './bot-result'

describe('result previews', () => {
  it('preserves unchanged lines, even between independent edits', () => {
    expect(diffLines('header\na\nkeep\nb\nend', 'header\nA\nkeep\nB\nend')).toEqual([
      ['context', 'header'], ['removed', 'a'], ['added', 'A'], ['context', 'keep'], ['removed', 'b'], ['added', 'B'], ['context', 'end'],
    ])
  })
  it('handles an entirely new file and an entirely deleted file', () => {
    expect(diffLines('', 'new')).toEqual([['added', 'new']])
    expect(diffLines('old', '')).toEqual([['removed', 'old']])
  })
  it('bounds the comparison and preserves both versions of a large replacement', () => {
    const before = Array.from({ length: 500 }, (_, i) => `old ${i}`)
    const after = Array.from({ length: 500 }, (_, i) => `new ${i}`)
    const lines = diffLines(before.join('\n'), after.join('\n'))
    expect(lines.filter(([k]) => k !== 'added').map(([, line]) => line)).toEqual(before)
    expect(lines.filter(([k]) => k !== 'removed').map(([, line]) => line)).toEqual(after)
  })
})
