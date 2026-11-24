import { describe, expect, it } from 'vitest'
import { changedParagraphs, groupTopics, paragraphs, removedParagraphs, restorable, splitSignals, topicStatus, type PlanBody, type ProjectTopic } from './topics-plans'

const topic = (id: string, group: ProjectTopic['group'], updated: number): ProjectTopic => ({
  id, project_id: 'p', thread_id: 't' + id, title: id, status: group === 'ended' ? 'closed' : 'open', stage: 'discussing', heat: 0,
  board: { conclusion: '', open_questions: [], rejected: [] }, created_at: 1, updated_at: updated, group, signals: 0, plans: [], tasks: [],
})

describe('topics and plans', () => {
  it('groups topics needs-you first, ended last, newest first', () => {
    const g = groupTopics([topic('a', 'ended', 5), topic('b', 'discussing', 1), topic('c', 'needs_you', 2), topic('d', 'discussing', 9), topic('e', 'executing', 3)])
    expect(g.map((x) => x.group)).toEqual(['needs_you', 'discussing', 'executing', 'ended'])
    expect(g[1].topics.map((t) => t.id)).toEqual(['d', 'b'])
    expect(groupTopics([topic('x', 'discussing', 1)]).map((x) => x.group)).toEqual(['discussing'])
  })

  it('says where a topic stands', () => {
    expect(topicStatus({ status: 'open', stage: 'discussing', heat: 12 })).toBe('讨论中 · 12 条线索')
    expect(topicStatus({ status: 'closed', stage: 'ended', close_reason: 'rejected', heat: 0 })).toBe('未通过')
  })

  it('splits pasted feedback on blank lines', () => {
    expect(splitSignals('登录太慢\n\n导出 PDF 呢？\n第二行\n\n\n---\n崩溃了')).toEqual(['登录太慢', '导出 PDF 呢？\n第二行', '崩溃了'])
    expect(splitSignals('一条\n两行')).toEqual(['一条\n两行'])
    expect(splitSignals('   ')).toEqual([])
  })

  it('restores ignored signals for 30 days', () => {
    const now = Date.now()
    expect(restorable({ status: 'ignored', triaged_at: now - 1000 }, now)).toBe(true)
    expect(restorable({ status: 'ignored', triaged_at: now - 31 * 24 * 3600 * 1000 }, now)).toBe(false)
    expect(restorable({ status: 'pending', triaged_at: now }, now)).toBe(false)
  })

  it('highlights what a new version changed', () => {
    const v1: PlanBody = { problem: '慢', approach: '加缓存\n\n用内存', out_of_scope: '不换框架', acceptance: ['P95<300ms'], risks: '回滚', tasks: [{ kind: 'dev', title: '做', goal: 'g', acceptance: 'a' }], delivery: 'branch' }
    const v2: PlanBody = { ...v1, approach: '加缓存\n\n用 Redis', acceptance: ['P95<300ms', '有监控'] }
    expect(changedParagraphs(v1, v2, 'approach')).toEqual([false, true])
    expect(removedParagraphs(v1, v2, 'approach')).toEqual(['用内存'])
    expect(changedParagraphs(v1, v2, 'acceptance')).toEqual([false, true])
    expect(changedParagraphs(undefined, v2, 'acceptance')).toEqual([false, false])
    expect(paragraphs(v2, 'delivery')).toEqual(['建分支'])
    expect(paragraphs({ ...v1, tasks: [...v1.tasks, { kind: 'review', title: '验收', goal: 'g', acceptance: 'a', depends_on: [0] }] }, 'tasks')[1]).toContain('（先做 1）')
  })
})
