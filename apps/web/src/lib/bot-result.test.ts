import { describe, expect, it } from 'vitest'
import { diffLines, latestTaskReport, linkedTaskCards, pendingTaskTodos, projectTaskFollowUps, taskAnchors, taskFollowUp, withoutShownHandoffNotes } from './bot-result'
import type { BotMessage, BotTeamItem, BotTodo } from './bot-api'

const row = (id: string, extra: Partial<BotMessage> = {}) => ({ id, about: [], ...extra }) as BotMessage

describe('task follow-ups', () => {
  const about = [{ type: 'task', id: 't1' }]
  const delegate = row('delegate', { kind: 'delegate', about })
  const report = row('report', { kind: 'report', from: 'system', about, body: 'assistant process', summary: 'old process prose', result_summary: 'result summary' })
  const intervening = row('chat', { kind: 'chat', about, summary: 'ordinary chat' })
  const notice = row('notice', { kind: 'info', from: 'system', presentation: 'todo', about, summary: 'not a result' })
  const review: BotTodo = { id: 'todo', kind: 'blocked_change', source_id: 't1', bot_id: 'lead', message_id: notice.id, created_at: 1,
    reason_code: 'needs_review', title: '等待审查',
    merge_todo: { task_id: 't1', revision: 1, reason: 'needs_review', path_count: 0, review_status: 'pending' } }
  const item = (state: BotTeamItem['state'], phase?: string): BotTeamItem => ({ id: 't1', task_id: 't1', helper_id: 'codex', title: 'task', state, phase, updated_at: 1 })
  function project(messages: BotMessage[], items: BotTeamItem[], todos: BotTodo[] = []) {
    const chains = linkedTaskCards(items)
    const byMessage = new Map(todos.flatMap((todo) => todo.message_id ? [[todo.message_id, todo] as const] : []))
    const anchors = taskAnchors(messages, chains.root, byMessage)
    return projectTaskFollowUps(messages, anchors, chains, items, pendingTaskTodos(todos), byMessage, new Set(), new Map())
  }

  it('uses the newest loaded event without guessing past states from old bodies or summaries', () => {
    const old = { ...report, id: 'old', body: '等待审查', summary: '等待审查', result_summary: undefined }
    const duplicate = { ...report, id: 'newest', result_summary: '新成果' }
    const { rows } = project([delegate, old, intervening, report, duplicate], [item('merged')])
    expect([...rows]).toEqual([['newest', expect.objectContaining({ anchor: delegate.id, category: '完成', detail: '已合并', summary: '新成果' })]])
  })

  it.each(['needs_review', 'conflict', 'ref_moved', 'tracked_local_changes', 'original_changed', 'writeback_not_confirmed', 'recovery_evidence_incomplete', 'new_code'])(
    'uses the open merge candidate (%s) even if finished-team data arrived first', (reason) => {
      const todo = { ...review, merge_todo: { task_id: 't1', revision: 1, reason, path_count: 0 } }
      const { rows } = project([delegate, report, notice], [item('merged')], [todo])
      expect([...rows.keys()]).toEqual([notice.id])
      expect(rows.get(notice.id)).toMatchObject({ anchor: delegate.id, category: '等你处理', summary: undefined })
    },
  )

  it('moves initial review to verified approval, then records a new completion without a summary', () => {
    const first = project([delegate, notice], [item('done')], [review])
    expect(first.rows.get(notice.id)).toMatchObject({ category: '等你处理', detail: '等待审查' })
    const approval = { ...review, message_id: 'approval', merge_todo: { task_id: 't1', revision: 1, reason: 'needs_review', path_count: 0, approval: true } }
    const messages: BotMessage[] = [delegate, notice, { ...notice, id: 'approval' },
      { ...report, id: 'wake', report_kind: 'approval', report_state: 'review_required', summary: '改动已通过审查，等你确认合并；候选已保留。' }]
    const second = project(messages, [item('done')], [approval])
    expect([...second.rows]).toEqual([['wake', expect.objectContaining({ category: '等你处理', detail: '审查已通过，等你确认合并', summary: undefined })]])
    const complete: BotMessage = { ...report, id: 'complete', report_kind: 'delivery', report_state: 'merged', summary: undefined }
    const third = project([...messages, intervening, complete], [item('merged')])
    expect([...third.rows.keys()]).toEqual(['wake', 'complete'])
    expect(third.rows.get(complete.id)).toMatchObject({ category: '完成', detail: '已合并', summary: undefined, anchor: delegate.id })
    const repeated = project([...messages, intervening, complete, { ...intervening, id: 'break' }, { ...complete, id: 'repeat' }], [item('merged')])
    expect([...repeated.rows.keys()]).toEqual(['wake', 'complete'])
  })

  it('deduplicates summary-only changes but keeps verified approval as a new detail in the same category', () => {
    const recordedReview: BotMessage = { ...report, report_kind: 'result', report_state: 'review_required' }
    const later = { ...recordedReview, id: 'later', result_summary: 'another summary' }
    const messages = [delegate, recordedReview, intervening, later]
    const unchanged = project(messages, [item('done')], [review])
    expect([...unchanged.rows.keys()]).toEqual([report.id])
    const approval = { ...review, merge_todo: { task_id: 't1', reason: 'needs_review', revision: 1, path_count: 0, approval: true } }
    const changed = project(messages, [item('done')], [approval])
    expect(changed.rows.get(report.id)).toMatchObject({ category: '等你处理', detail: '等待审查' })
    expect(changed.rows.get(later.id)).toMatchObject({ category: '等你处理', detail: '审查已通过，等你确认合并', summary: 'another summary' })
  })

  it('uses an explicit completion marker instead of a previous render to show an empty completion', () => {
    const empty = { ...report, result_summary: undefined }
    expect(project([delegate, empty], [item('done')]).rows.size).toBe(0)
    const finished: BotMessage = { ...empty, report_kind: 'result', report_state: 'done' }
    const withoutChanges = { ...item('done'), file_count: 0 }
    expect(project([delegate, finished], [withoutChanges]).rows.get(finished.id)).toMatchObject({ category: '完成', detail: '执行结束', summary: undefined })
    expect(project([delegate, finished], [{ ...withoutChanges, file_count: 1 }]).rows.size).toBe(0)
    expect(project([delegate, { ...finished, from: 'bot:lead' }], [withoutChanges]).rows.size).toBe(0)
  })

  it('collapses unchanged contiguous completion into the latest row without carrying an old result summary', () => {
    const state = [item('done')]
    expect(project([delegate, report], state).rows.get(report.id)?.summary).toBe('result summary')
    const empty = { ...report, id: 'empty', result_summary: undefined }
    for (const latest of [empty, notice]) {
      const messages = [delegate, report, latest]
      const expected = [[latest.id, expect.objectContaining({ category: '完成', detail: '执行结束', summary: undefined })]]
      expect([...project(messages, state).rows]).toEqual(expected)
    }
    const newestResult = { ...report, id: 'result', result_summary: 'different result' }
    const updated = project([delegate, report, newestResult], state)
    expect([...updated.rows]).toEqual([[newestResult.id, expect.objectContaining({ summary: newestResult.result_summary })]])
  })

  it('takes only result summaries, and never repeats a detail or same-task todo title', () => {
    const blocked: BotTodo = { ...review, kind: 'blocked_work', title: '找不到验收命令' }
    const state = [item('blocked')]
    expect(project([delegate, { ...report, result_summary: blocked.title }], state, [blocked]).rows.get(report.id)?.summary).toBeUndefined()
    expect(project([delegate, { ...report, result_summary: '受阻' }], state).rows.get(report.id)?.summary).toBeUndefined()
    expect(project([delegate, { ...report, result_summary: undefined }], state).rows.get(report.id)?.summary).toBeUndefined()
    expect(project([delegate, report], state).rows.get(report.id)?.summary).toBe('result summary')
    expect(project([delegate, { ...notice, kind: 'delegate' }], state).rows.get(notice.id)?.summary).toBeUndefined()
    expect(project([delegate, report], []).rows.size).toBe(0)
  })

  it.each(['approval', 'status', 'delivery', 'result'] as const)('honors the report_kind marker for historical %s reports without matching text prefixes', (report_kind) => {
    const summary = '等待审查，候选中新增了只读预览'
    const historical = { ...report, report_kind, report_state: 'review_required', result_summary: summary }
    expect(project([delegate, historical], [item('running')]).rows.get(report.id)?.summary).toBe(report_kind === 'result' ? summary : undefined)
  })

  it('keeps the task card’s explicit result through later approval and delivery reports', () => {
    const approval: BotMessage = { ...report, id: 'approval', report_kind: 'approval', summary: '审批标题', result_summary: undefined }
    const delivery: BotMessage = { ...approval, id: 'delivery', report_kind: 'delivery', summary: '已合并' }
    expect(latestTaskReport([delegate, report, approval, delivery], 't1')).toBe(report)
    expect(latestTaskReport([delegate, approval, delivery], 't1')).toBe(delivery)
  })

  it('uses structured merge task identity even without an about ref and shares anchors with linked repairs', () => {
    const legacy = { ...notice, about: [] }
    const byMessage = new Map([[legacy.id, review]])
    expect(taskAnchors([legacy, report], undefined, byMessage).get('t1')).toBe(legacy.id)
    const repair = { ...report, id: 'repair-report', about: [{ type: 'task', id: 'repair' }] }
    const items = [item('done'), { ...item('running', 'prompting'), task_id: 'repair', follows: 't1' }]
    const chain = linkedTaskCards(items)
    expect(taskFollowUp(repair, taskAnchors([legacy, report, repair], chain.root, byMessage), chain.root)).toBe(legacy.id)
    const { rows } = project([legacy, report, repair], items, [review])
    expect([...rows.keys()]).toEqual([repair.id])
    expect(rows.get(repair.id)).toMatchObject({ category: '进行中', detail: '解决冲突', anchor: legacy.id })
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
