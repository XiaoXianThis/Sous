import { describe, expect, it } from 'vitest'
import { diffLines, withoutShownHandoffNotes, withoutShownReviewReports } from './bot-result'
import type { BotMessage, BotTodo } from './bot-api'

const row = (id: string, extra: Partial<BotMessage> = {}) => ({ id, about: [], ...extra }) as BotMessage

describe('review reports', () => {
  const todo = { id: 'todo', kind: 'blocked_change', source_id: 't1', bot_id: 'lead', message_id: 'ask', created_at: 1,
    action: { type: 'review_change', object_id: 't1' } } as BotTodo
  const ask = row('ask', { kind: 'info', presentation: 'todo', body: '需要重新审查', about: [{ type: 'task', id: 't1' }] })
  const wake = row('wake', { kind: 'report', presentation: 'event', body: '需要重新审查', about: [{ type: 'task', id: 't1' }] })
  it('shows the review notice once, as the open todo', () => {
    expect(withoutShownReviewReports([ask, wake], [todo]).map((m) => m.id)).toEqual(['ask'])
  })
  it('keeps reports with other text, for other tasks, or once the todo closes', () => {
    const done = row('done', { kind: 'report', body: '已完成', about: [{ type: 'task', id: 't1' }] })
    const other = row('other', { kind: 'report', body: '需要重新审查', about: [{ type: 'task', id: 't2' }] })
    expect(withoutShownReviewReports([ask, wake, done, other], [todo]).map((m) => m.id)).toEqual(['ask', 'done', 'other'])
    expect(withoutShownReviewReports([ask, wake], []).map((m) => m.id)).toEqual(['ask', 'wake'])
  })
})

describe('handoff notes', () => {
  it('drops a note only when its handoff row is loaded', () => {
    const moved = row('moved', { handoff: { by: 'sup' }, note_id: 'note' })
    expect(withoutShownHandoffNotes([moved, row('note'), row('other')]).map((m) => m.id)).toEqual(['moved', 'other'])
    expect(withoutShownHandoffNotes([row('note'), row('other', { note_id: 'note' })]).map((m) => m.id)).toEqual(['note', 'other'])
  })
})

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
