import { describe, expect, it } from 'vitest'
import { answerOf, delivery, foldReply, reportedTasks, shownAt, unreadCount } from './chat-view'
import type { Message } from './types'

const m = (seq: number, extra: Partial<Message> = {}): Message =>
  ({ id: `m${seq}`, thread_id: 't', seq, role: 'assistant', content: 'x', created_at: seq, ...extra }) as Message

describe('foldReply', () => {
  it('leaves six lines alone', () => {
    const text = ['1', '2', '3', '4', '5', '6'].join('\n')
    expect(foldReply(text)).toEqual({ folded: false, head: text })
  })
  it('folds a longer reply to its first paragraph', () => {
    const text = '结论：都好了。\n\n第二段\n3\n4\n5\n6\n7'
    expect(foldReply(text)).toEqual({ folded: true, head: '结论：都好了。' })
  })
  it('keeps three lines of a long first paragraph and never cuts inside a code fence', () => {
    expect(foldReply('a\nb\nc\nd\ne\nf\ng\nh').head).toBe('a\nb\nc')
    expect(foldReply('看这里\n```\n1\n2\n3\n4\n5\n```').head).toBe('看这里')
  })
})

describe('shownAt', () => {
  it('hides reports always and system lines below 全部', () => {
    expect(shownAt(m(1, { kind: 'report' }), 'all')).toBe(false)
    for (const kind of ['trigger', 'inspector', 'silent'] as const) {
      expect(shownAt(m(1, { kind }), 'brief')).toBe(false)
      expect(shownAt(m(1, { kind }), 'all')).toBe(true)
    }
    expect(shownAt(m(1, { kind: 'step' }), 'brief')).toBe(false)
    expect(shownAt(m(1, { kind: 'step' }), 'standard')).toBe(true)
    expect(shownAt(m(1, { kind: 'ask' }), 'brief')).toBe(true)
  })
})

describe('delivery', () => {
  const user = m(5, { role: 'user' })
  it('is 已发送, then 已读, then ✓✓ once answered or handled silently', () => {
    expect(delivery(user, [user])).toBe('sent')
    expect(delivery({ ...user, seen: true }, [user])).toBe('read')
    expect(delivery(user, [user, m(6, { kind: 'step', reply_to: 5 })])).toBe('sent')
    expect(delivery(user, [user, m(6, { kind: 'silent', reply_to: 5 })])).toBe('done')
    expect(delivery(user, [user, m(7, { reply_to: 6 })])).toBe('done')
  })
})

describe('unreadCount', () => {
  it('counts replies, notices and asks after the seen seq', () => {
    const list = [m(1), m(2, { kind: 'notice' }), m(3, { kind: 'silent' }), m(4, { kind: 'report' }), m(5, { role: 'user' }), m(6, { kind: 'ask' }), m(7, { streaming: true })]
    expect(unreadCount(list, 0)).toBe(3)
    expect(unreadCount(list, 2)).toBe(1)
    expect(unreadCount(list, 6)).toBe(0)
  })
})

describe('reports and asks', () => {
  it('places a task card at its first report', () => {
    const at = reportedTasks([m(3, { kind: 'report', task_id: 'a' }), m(9, { kind: 'report', task_id: 'a' }), m(5, { kind: 'report', task_id: 'b' })])
    expect([...at]).toEqual([['a', 3], ['b', 5]])
  })
  it('finds the answer to an ask', () => {
    const ask = m(1, { kind: 'ask', options: ['好', '不'] })
    expect(answerOf(ask, [ask])).toBeUndefined()
    expect(answerOf(ask, [ask, m(2, { role: 'user', content: '好', context: { reply_to: 'm1' } })])).toBe('好')
  })
})
