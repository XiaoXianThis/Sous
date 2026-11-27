import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { ApiError } from './api'
import { botApi, type Bot, type BotConversation, type BotMessage, type BotMessagesPage, type BotReceipt } from './bot-api'
import { BotSession, isBotThinking } from './bot-session'
import type { HubEvent } from './types'

const lead: Bot = { id: 'lead', kind: 'lead', project_id: 'project', name: '官网', avatar: { kind: 'initial', value: '官' }, persona: '', profile_version: 7, perm_version: 7 }
const row: BotConversation = { id: 'conversation', kind: 'main', bot_id: lead.id, project_id: lead.project_id, title: lead.name,
  archived: false, read_only: false, updated_at: 1000, last_message_seq: 0, unread_count: 0, needs_user_count: 0, running_count: 0 }
const id = row.id
const receipt = (state: BotReceipt['state'], session_lost = false): BotReceipt => ({ recipient: 'bot:lead', authority: 'instruction', state, session_lost })
const msg = (key: string, seq: number, from: string, receipts: BotReceipt[] = []): BotMessage => ({ id: key, seq, conversation_id: id, from,
  to: from === 'user' ? ['bot:lead'] : ['user'], kind: 'chat', copies: [], about: [], authority: 'instruction', body: key, attachments: [], refs: [], urgent: false, wait: false,
  presentation: 'bubble', legacy: false, receipts, created_at: 1000 })
const page = (messages: BotMessage[] = [], next_before?: string, last_seq = 7): BotMessagesPage => ({ messages, next_before, parts: [], last_seq })
const event = (type: string, seq: number, payload: object): HubEvent => ({ seq, type, id: `${type}-${seq}`, ts: 1000, actor: 'system', payload: { conversation_id: id, bot_id: lead.id, ...payload } })

let session: BotSession
beforeEach(() => {
  session = new BotSession()
  vi.spyOn(botApi, 'conversations').mockResolvedValue({ conversations: [row], last_seq: 7 })
  vi.spyOn(botApi, 'bots').mockResolvedValue({ bots: [lead], last_seq: 10 })
  vi.spyOn(botApi, 'todos').mockResolvedValue({ todos: [], counts: { access: 0, plan: 0, ask: 0, blocked_change: 0 }, last_seq: 11 })
})
afterEach(() => { session.reset(); vi.restoreAllMocks() })

describe('Bot source selection', () => {
  it('falls back only on the documented disabled response', async () => {
    vi.mocked(botApi.conversations).mockRejectedValueOnce(new ApiError(404, 'not_found', '找不到'))
    expect(await session.start()).toBe(false)
    expect(botApi.bots).not.toHaveBeenCalled()
    vi.mocked(botApi.conversations).mockRejectedValueOnce(new ApiError(503, 'unavailable', '暂不可用'))
    await expect(session.start()).rejects.toThrow('暂不可用')
  })

  it('takes the replay watermark only from the first conversation snapshot', async () => {
    vi.mocked(botApi.conversations).mockResolvedValueOnce({ conversations: [row], next_cursor: 'next', last_seq: 7 })
      .mockResolvedValueOnce({ conversations: [{ ...row, id: 'other' }], last_seq: 10 })
    expect(await session.start()).toBe(true)
    expect(botApi.conversations).toHaveBeenLastCalledWith({ cursor: 'next' })
    expect(session.state.conversations.map((r) => r.id)).toEqual([id, 'other'])
    expect(session.seq).toBe(7)
  })
})

it('refreshes collaboration and question projections from HTTP rather than WS payload data', async () => {
  const cid = 'collab'
  const first = { id: cid, participants: [lead.id, 'peer'], topic: '导航', started_at: 1, read_only: false }
  const ended = { ...first, read_only: true, ended_at: 2, stop_reason: 'closed' }
  const list = vi.spyOn(botApi, 'collaborations').mockResolvedValueOnce({ items: [first] }).mockResolvedValue({ items: [ended] })
  vi.spyOn(botApi, 'collaboration').mockResolvedValueOnce({ collaboration: first, events: [], messages: [] })
    .mockResolvedValue({ collaboration: ended, events: [], messages: [] })
  const queue = vi.spyOn(botApi, 'collaborationQueue').mockResolvedValueOnce({ total: 41 }).mockResolvedValue({ total: 0 })
  const escalation = { question_id: 'ask', conversation_id: id, from_layer: 'lead', to_layer: 'supervisor', waited_minutes: 10, at: 10, automatic: true } as const
  const messages = vi.spyOn(botApi, 'messages').mockResolvedValueOnce({ ...page([msg('ask', 1, 'agent:helper')]), question_events: [] })
    .mockResolvedValue({ ...page([msg('ask', 1, 'agent:helper')]), question_events: [escalation] })
  const questions = vi.spyOn(botApi, 'openQuestions').mockResolvedValue({ items: [] })
  await session.start()
  await Promise.all([session.collaborations(), session.collaboration(cid), session.collaborationQueue(lead.id), session.page(id, 'around', 'ask')])
  const unwatch = session.watch(id)
  session.event(event('bot.collaboration.changed', 8, { collaboration_id: cid, read_only: false }))
  session.event(event('bot.collaboration.queue.changed', 9, { collaboration_id: cid, total: 49 }))
  session.event(event('bot.collaboration.question.changed', 10, { waited_minutes: 99 }))
  await vi.waitFor(() => {
    expect(session.state.collaborationDetails[cid].collaboration).toEqual(ended)
    expect(session.state.collaborationQueues[lead.id]).toBe(0)
    expect(session.state.messages[id].question_events).toEqual([escalation])
    expect(session.state.openQuestions).toEqual([])
  })
  expect(session.state.messages[id].around).toBe('ask')
  expect(list).toHaveBeenCalledTimes(2)
  expect(queue).toHaveBeenCalledTimes(2)
  expect(messages).toHaveBeenCalledTimes(2)
  expect(questions).toHaveBeenCalledOnce()
  unwatch()
})

describe('Bot result teams', () => {
  it('keeps finished items out of the live team and refreshes both views on a change', async () => {
    const base = { bot_id: lead.id, max_parallel: 1, running_count: 0, queued_count: 0, pools: [] as [], last_seq: 7 }
    const item = { id: 'work', task_id: 'work', helper_id: '', title: '成果', state: 'done' as const, updated_at: 1 }
    let files = 12
    const team = vi.spyOn(botApi, 'team').mockImplementation(async (_, finished) => ({ ...base, items: finished ? [{ ...item, file_count: files }] : [] }))
    await session.start()
    await Promise.all([session.team(lead.id), session.teamWithResults(lead.id)])
    expect(team.mock.calls).toEqual([[lead.id, false], [lead.id, true]])
    expect(session.state.teams[lead.id].items).toEqual([])
    expect(session.state.teamsWithResults[lead.id].items[0].file_count).toBe(12)
    files = 0
    session.event(event('bot.team.changed', 8, {}))
    await vi.waitFor(() => expect(session.state.teamsWithResults[lead.id].items[0].file_count).toBe(0))
    expect(team.mock.calls.slice(2)).toEqual([[lead.id, false], [lead.id, true]])
  })

  it('refreshes a cached child capsule on a merge event without a conversation ID', async () => {
    const child: BotConversation = { ...row, id: 'child', kind: 'agent', subject_id: 'work' }
    const agent = { id: 'agent', task_id: 'work', state: 'done', phase: 'merging' }
    const detail = vi.spyOn(botApi, 'conversation')
      .mockResolvedValueOnce({ conversation: { ...child, agent }, bot: lead, children: [], last_seq: 7 })
      .mockResolvedValueOnce({ conversation: { ...child, agent: { ...agent, state: 'merged', phase: undefined } }, bot: lead, children: [], last_seq: 8 })
    await session.start()
    await session.detail(child.id)
    session.event(event('bot.team.changed', 8, { conversation_id: undefined, task_id: 'work', reason: 'merge' }))
    await vi.waitFor(() => expect(session.state.details[child.id].conversation.agent?.state).toBe('merged'))
    expect(detail.mock.calls).toEqual([[child.id], [child.id]])
  })
})

describe('Bot work snapshots', () => {
  it('refetches protected quota and warning snapshots on change and clears failed reads', async () => {
    const pool = { id: 'shared', label: '共享池', source: 'provider', state: 'normal', config_version: 1,
      active_leases: 1, configured_limit: 2, effective_limit: 2, waiting_count: 0 } as const
    const warning = { id: 'warn', project_id: 'project', kind: 'declared_overlap', state: 'active', revision: 1, updated_at: 1,
      tasks: [{ task_id: 'task', title: '改登录' }], paths: ['login.ts'], path_count: 1 } as const
    const quota = vi.spyOn(botApi, 'quotaPools').mockResolvedValue({ pools: [pool], last_seq: 8 })
    const warnings = vi.spyOn(botApi, 'workWarnings').mockResolvedValue({ warnings: [{ ...warning, tasks: [...warning.tasks], paths: [...warning.paths] }], last_seq: 8 })
    await session.start()
    await Promise.all([session.quota(), session.warnings(lead.id)])
    expect(session.state.quotaPools).toEqual([pool])
    expect(session.state.warnings[lead.id]).toEqual([warning])
    quota.mockRejectedValueOnce(new ApiError(404, 'not_found', '找不到'))
    warnings.mockRejectedValueOnce(new ApiError(403, 'forbidden', '不可见'))
    session.event(event('bot.quota.changed', 9, { pool_id: pool.id, reason: 'available' }))
    session.event(event('bot.work.warning.changed', 10, { warning_id: warning.id, revision: 2, action: 'resolve' }))
    await vi.waitFor(() => {
      expect(session.state.quotaPools).toEqual([])
      expect(session.state.warnings[lead.id]).toEqual([])
    })
  })

  it('does not fabricate a Bot receipt for an accepted agent send', async () => {
    vi.spyOn(botApi, 'messages').mockResolvedValue(page())
    const send = vi.spyOn(botApi, 'send').mockResolvedValue({ conversation_id: id, message_id: 'saved', seq: 8, receipt_state: 'sending', replayed: false })
    await session.start()
    await session.latest(id)
    const draft = { client_message_id: 'client', body: '继续', to: 'agent:worker', delivery: 'interrupt' } as const
    await session.send(id, draft)
    expect(send).toHaveBeenCalledWith(id, draft)
    expect(session.state.messages[id].messages).toEqual([])
  })
})

describe('Bot todo invalidation', () => {
  it('removes blocked work and rereads the separate count', async () => {
    const todos = vi.mocked(botApi.todos)
    const counts = { ...((await botApi.todos()).counts), blocked: 1 }
    todos.mockResolvedValueOnce({ todos: [{ id: 'blocked', source_id: 'task', kind: 'blocked_work', bot_id: lead.id, created_at: 1 }], counts, last_seq: 7 })
    await session.start()
    expect(session.state.todos?.counts.blocked).toBe(1)
    todos.mockResolvedValueOnce({ todos: [], counts: { ...counts, blocked: 0 }, last_seq: 8 })
    session.event(event('bot.todo.changed', 8, { kind: 'blocked_work', todo_id: 'blocked', action: 'remove' }))
    expect(session.state.todos?.todos).toEqual([])
    await vi.waitFor(() => expect(session.state.todos?.counts.blocked).toBe(0))
    expect(todos).toHaveBeenLastCalledWith({ cursor: undefined })
  })

  it.each([
    { expired_outcome: 'reminded' },
    { closed_reason: 'stopped' },
  ] as const)('keeps the stopped frame scoped and updates the ask snapshot in place (%j)', async (outcome) => {
    const first = { ...msg('first-ask', 3, 'agent:worker'), kind: 'ask' } as const
    const second = { ...msg('second-ask', 4, 'agent:worker'), kind: 'ask' } as const
    const get = vi.spyOn(botApi, 'messages').mockResolvedValue(page([first, second], 'before'))
    await session.start()
    await session.page(id, 'around', first.id)
    get.mockImplementation(async (_, params) => page(params?.around === second.id ? [{ ...second, ...outcome }] : [first]))
    session.event(event('bot.todo.changed', 8, { kind: 'ask', todo_id: 'ask:1', message_id: first.id, action: 'remove', reason_code: 'stopped' }))
    session.event(event('bot.todo.changed', 9, { kind: 'ask', todo_id: 'ask:2', message_id: second.id, action: 'remove' }))
    expect([...session.state.stoppedAsks[id]]).toEqual([first.id])
    await vi.waitFor(() => expect(session.state.messages[id]).toMatchObject({
      around: first.id, next_before: 'before', messages: [first, { ...second, ...outcome }],
    }))
  })
})

describe('Bot model retry', () => {
  const original = msg('original', 8, 'user', [receipt('delivered')])
  const failed = (turn_no: number, retryable = true) => ({ ...original, model_failure: { turn_no, retryable } })
  const current = () => session.state.messages[id].messages.find((m) => m.id === original.id)!

  it('shows only the receipt while its turn waits and restores thinking only for the live turn', async () => {
    const waiting = { ...original, model_failure: { turn_no: 1, retryable: false, retry_attempt: 2 } }
    const messages = vi.spyOn(botApi, 'messages').mockResolvedValue(page([original]))
    await session.start(); session.watch(id)
    await session.latest(id)
    const transition = (seq: number, turn_no: number, state: string, conversation_id = id) =>
      session.event(event('bot.turn.state', seq, { turn_no, state, conversation_id, reason_code: state === 'retrying' ? 'model_failed' : '' }))
    const thinking = () => isBotThinking(session.state, id)
    transition(8, 1, 'started')
    transition(9, 1, 'started', 'other')
    expect(thinking()).toBe(true)
    messages.mockResolvedValue(page([waiting], undefined, 10))
    transition(10, 1, 'retrying')
    expect(thinking()).toBe(false)
    expect(isBotThinking(session.state, 'other')).toBe(true)
    await vi.waitFor(() => expect(current()).toEqual(waiting))
    messages.mockResolvedValue(page([original], undefined, 11))
    transition(11, 1, 'resumed')
    expect(thinking()).toBe(false) // do not briefly show thinking beside the stale waiting receipt
    await vi.waitFor(() => expect(thinking()).toBe(true))
    messages.mockResolvedValue(page([waiting], undefined, 12))
    transition(12, 2, 'started')
    transition(13, 1, 'retrying') // a delayed transition cannot hide a newer turn
    expect(thinking()).toBe(true)
    expect(isBotThinking(session.state, 'other')).toBe(true)
  })

  it.each(['model_failed', 'model_limit', 'model_unconfirmed'])('reads a %s failure from Core without attributing it to a later input', async (reason_code) => {
    const later = msg('later', 9, 'user', [receipt('delivered')])
    const messages = vi.spyOn(botApi, 'messages').mockResolvedValue(page([original, later], undefined, 9))
    await session.start(); session.watch(id)
    await session.latest(id)
    messages.mockResolvedValue(page([failed(4, false), later], undefined, 11))
    session.event(event('bot.turn.state', 11, { turn_no: 4, state: 'blocked', reason_code }))
    await vi.waitFor(() => expect(current().model_failure).toEqual({ turn_no: 4, retryable: false }))
    expect(session.state.messages[id].messages[1]).toEqual(later)
  })

  it('retries the exact original turn, keeps the delivered receipt, and refreshes the anchored history in place', async () => {
    const request = vi.spyOn(botApi, 'retryMessage').mockResolvedValue({ turn_no: 4 })
    const messages = vi.spyOn(botApi, 'messages').mockResolvedValue(page([original], 'cursor', 9))
    await session.start(); session.watch(id)
    await session.page(id, 'around', original.id)
    const model_failure = { turn_no: 4, retryable: true, reason: 'tool_arguments' } as const
    messages.mockResolvedValue(page([{ ...original, model_failure }], 'cursor', 10))
    session.event(event('bot.turn.state', 10, { turn_no: 4, state: 'blocked', reason_code: 'tool_arguments' }))
    await vi.waitFor(() => expect(current().model_failure).toEqual(model_failure))
    messages.mockClear()
    // Even a response that still includes the accepted turn cannot re-enable retry.
    await session.retryMessage(id, original.id, 4)
    expect(request).toHaveBeenCalledExactlyOnceWith(id, original.id, 4)
    await vi.waitFor(() => expect(messages).toHaveBeenLastCalledWith(id, { around: original.id }))
    expect(current().model_failure).toBeUndefined()
    expect(current().receipts).toEqual(original.receipts)
    expect(session.state.messages[id]).toMatchObject({ around: original.id, next_before: 'cursor' })
    session.event(event('bot.message.receipt', 11, { message_id: original.id, receipt: receipt('replied') }))
    expect(current().receipts[0].state).toBe('replied')
  })

  it('keeps the reason on the exact refreshed turn despite an earlier retry acknowledgement', async () => {
    let finish!: (ack: { turn_no: number }) => void
    vi.spyOn(botApi, 'retryMessage').mockImplementation(() => new Promise((resolve) => { finish = resolve }))
    const later = msg('later', 9, 'user', [receipt('delivered')])
    const messages = vi.spyOn(botApi, 'messages').mockResolvedValue(page([failed(4), later], 'cursor', 9))
    await session.start(); session.watch(id)
    await session.page(id, 'around', original.id)
    const retry = session.retryMessage(id, original.id, 4)
    const model_failure = { turn_no: 5, retryable: true, reason: 'tool_arguments' } as const
    messages.mockResolvedValue(page([{ ...original, model_failure }, later], 'cursor', 11))
    session.event(event('bot.turn.state', 11, { turn_no: 5, state: 'blocked', reason_code: 'tool_arguments' }))
    await vi.waitFor(() => expect(current().model_failure).toEqual(model_failure))
    finish({ turn_no: 4 })
    await retry
    expect(session.state.messages[id]).toMatchObject({ around: original.id, next_before: 'cursor' })
    expect(session.state.messages[id].messages).toEqual([{ ...original, model_failure }, later])
  })

  it.each(['completed', 'exhausted'])('updates a parked retry to %s from a newer matching row, not a stale targeted page', async (outcome) => {
    const anchor = msg('older-anchor', 2, 'bot:lead')
    const waiting = { ...original, model_failure: { turn_no: 4, retryable: false, retry_attempt: 3 } }
    const settled = outcome === 'completed' ? original : {
      ...original, model_failure: { turn_no: 4, retryable: true, retry_exhausted: true },
    }
    const messages = vi.spyOn(botApi, 'messages').mockResolvedValue(page([anchor, waiting], 'cursor', 9))
    await session.start(); session.watch(id)
    await session.page(id, 'around', anchor.id)

    let release!: (value: BotMessagesPage) => void
    messages.mockImplementation(async (_id, query) => query?.around
      ? new Promise<BotMessagesPage>((resolve) => { release = resolve })
      : page([settled, msg('tail-only', 12, 'bot:lead')], undefined, 12))
    session.event(event('bot.turn.state', 10, { turn_no: 4, state: 'started' }))
    await vi.waitFor(() => expect(release).toBeDefined())
    session.event(event('bot.message.created', 12, { message_id: 'tail-only' }))
    await vi.waitFor(() => expect(current().model_failure).toEqual(settled.model_failure))
    const emitted = session.snapshot()
    release(page([waiting], undefined, 10))
    await vi.waitFor(() => expect(session.snapshot()).toBeGreaterThan(emitted))
    expect(session.state.messages[id]).toMatchObject({ around: anchor.id, next_before: 'cursor', messages: [anchor, settled] })
    expect(current().model_failure).toEqual(settled.model_failure)
  })

  it('refreshes a stale conflict instead of retrying automatically', async () => {
    const request = vi.spyOn(botApi, 'retryMessage').mockRejectedValue(new ApiError(409, 'conflict', 'stale'))
    const messages = vi.spyOn(botApi, 'messages').mockResolvedValue(page([failed(4)], undefined, 9))
    await session.start()
    await session.latest(id)
    messages.mockResolvedValue(page([failed(4, false)], undefined, 10))
    await expect(session.retryMessage(id, original.id, 4)).rejects.toMatchObject({ status: 409 })
    await vi.waitFor(() => expect(current().model_failure?.retryable).toBe(false))
    expect(request).toHaveBeenCalledTimes(1)
  })
})

describe('Supervisor relay invalidation', () => {
  const sup = 'supervisor'
  const request = { ...msg('root', 8, 'user'), conversation_id: sup, relay: {
    conversation_id: id, message_id: 'copy', recipient: 'bot:lead', state: 'read' as const,
  } }

  const original = { ...request, relay: undefined, receipts: [receipt('read')] }
  const answered = { ...request, relay: { ...request.relay, state: 'replied' as const, reply_message_id: 'answer', reply: '323' } }
  const marker = { ...msg('transfer', 90, 'system'), presentation: 'event' as const, handoff: {
    by: 'sup', original_message_id: original.id, target_conversation_id: id, target_message_id: 'copy',
  } }
  const created = (seq: number, conversation_id: string, message_id: string) =>
    session.event(event('bot.message.created', seq, { conversation_id, message_id }))

  it('shows a first transfer and the real reply on the same parked row without moving the anchor', async () => {
    const neighbor = msg('neighbor', 5, 'bot:sup') // Server order, not numeric order across parts.
    const messages = vi.spyOn(botApi, 'messages').mockResolvedValue(page([original, neighbor], 'older', 9))
    await session.start(); session.watch(sup)
    await session.page(sup, 'around', original.id)

    messages.mockResolvedValue(page([{ ...request, body: 'not the parked body', receipts: [receipt('delivered')] }, marker], undefined, 91))
    created(91, sup, marker.id)
    await vi.waitFor(() => expect(session.state.messages[sup].messages[0].relay).toEqual(request.relay))
    expect(session.state.messages[sup].messages[0]).toMatchObject({ body: original.body, receipts: original.receipts })

    messages.mockResolvedValue(page([answered, marker], undefined, 92))
    created(92, id, 'answer')
    await vi.waitFor(() => expect(session.state.messages[sup].messages[0].relay).toEqual(answered.relay))
    expect(session.state.messages[sup]).toMatchObject({ around: original.id, next_before: 'older' })
    expect(session.state.messages[sup].messages).toEqual([{ ...original, relay: answered.relay }, neighbor])
    expect(messages).toHaveBeenCalledWith(sup, { around: original.id })
  })

  it('uses the transfer marker to reread only the non-adjacent original outside the latest page', async () => {
    const unrelated = msg('unrelated', 7, 'user')
    const messages = vi.spyOn(botApi, 'messages').mockResolvedValue(page([unrelated, original], 'older', 9))
    await session.start(); session.watch(sup)
    await session.page(sup, 'around', unrelated.id)
    messages.mockClear().mockImplementation(async (_id, query) => query?.around === original.id
      ? page([request, msg('outside', 10, 'bot:sup')], undefined, 91)
      : page([marker], undefined, 91))

    created(91, sup, marker.id)
    await vi.waitFor(() => expect(session.state.messages[sup].messages[1].relay).toEqual(request.relay))
    expect(messages.mock.calls).toEqual([[sup], [sup, { around: original.id }]])
    expect(session.state.messages[sup]).toMatchObject({ around: unrelated.id, next_before: 'older', messages: [unrelated, { ...original, relay: request.relay }] })
  })

  it('rejects an older targeted relay response arriving after a newer latest projection', async () => {
    const messages = vi.spyOn(botApi, 'messages').mockResolvedValue(page([request], 'older', 9))
    await session.start(); session.watch(sup)
    await session.page(sup, 'around', request.id)

    const newer = { ...request, relay: { ...request.relay, state: 'read' as const }, receipts: [receipt('read')] }
    const stale = { ...request, relay: { ...request.relay, model_failure: { turn_no: 2, retryable: true } }, receipts: [receipt('delivered')] }
    let release!: (value: BotMessagesPage) => void
    messages.mockClear().mockImplementation(async (_id, query) => query?.around
      ? new Promise<BotMessagesPage>((resolve) => { release = resolve })
      : page([newer, marker], undefined, 92))
    session.event(event('bot.turn.state', 91, { turn_no: 2, state: 'blocked', reason_code: 'model_failed' }))
    await vi.waitFor(() => expect(release).toBeDefined())
    created(92, sup, marker.id)
    await vi.waitFor(() => expect(session.state.messages[sup].messages[0].receipts).toEqual(newer.receipts))
    const emitted = session.snapshot()
    release(page([stale], undefined, 91))
    await vi.waitFor(() => expect(session.snapshot()).toBeGreaterThan(emitted))
    expect(session.state.messages[sup]).toMatchObject({ around: request.id, next_before: 'older', messages: [newer] })
    expect(session.state.messages[sup].messages[0].relay?.model_failure).toBeUndefined()
  })

  it('refreshes a parked supervisor message when its lead actually replies', async () => {
    const answered = { ...request, relay: { ...request.relay, state: 'replied' as const, reply_message_id: 'answer', reply: '未核实' } }
    const messages = vi.spyOn(botApi, 'messages').mockResolvedValue(page([request], 'older', 9))
    await session.start()
    session.watch(sup)
    await session.page(sup, 'around', request.id)
    messages.mockClear()
    session.event(event('bot.message.created', 10, { conversation_id: 'other-lead', message_id: 'unrelated' }))
    expect(messages).not.toHaveBeenCalled()
    messages.mockResolvedValue(page([answered], undefined, 11))
    session.event(event('bot.message.created', 11, { message_id: 'answer' }))
    await vi.waitFor(() => expect(session.state.messages[sup].messages[0].relay).toEqual(answered.relay))
    expect(messages).toHaveBeenCalledWith(sup, { around: request.id })
    expect(session.state.messages[sup]).toMatchObject({ around: request.id, next_before: 'older' })
  })

  it('updates and clears an exhausted nested relay failure without inventing a reply', async () => {
    const waiting = { ...request, relay: { ...request.relay, model_failure: { turn_no: 4, retryable: false, retry_attempt: 3 } } }
    const exhausted = { ...request, relay: { ...request.relay, model_failure: { turn_no: 4, retryable: true, retry_exhausted: true } } }
    const messages = vi.spyOn(botApi, 'messages').mockResolvedValue(page([waiting], 'older', 9))
    await session.start(); session.watch(sup)
    await session.page(sup, 'around', request.id)
    const relay = () => session.state.messages[sup].messages[0].relay

    messages.mockResolvedValue(page([exhausted], undefined, 10))
    session.event(event('bot.turn.state', 10, { turn_no: 4, state: 'blocked', reason_code: 'model_failed' }))
    await vi.waitFor(() => expect(relay()).toEqual(exhausted.relay))
    messages.mockResolvedValue(page([request], undefined, 11))
    session.event(event('bot.turn.state', 11, { turn_no: 5, state: 'started' }))
    await vi.waitFor(() => expect(relay()).toEqual(request.relay))
    expect(session.state.messages[sup]).toMatchObject({ around: request.id, next_before: 'older' })
  })

  it('reloads the lead failure without inferring a reply from a turn change', async () => {
    const failed = { ...request, relay: { ...request.relay, model_failure: { turn_no: 2, retryable: true, cause: 'auth_failed' as const } } }
    const messages = vi.spyOn(botApi, 'messages').mockResolvedValue(page([request], undefined, 9))
    await session.start()
    session.watch(sup)
    await session.latest(sup)
    messages.mockResolvedValue(page([failed], undefined, 10))
    session.event(event('bot.turn.state', 10, { turn_no: 2, state: 'blocked', reason_code: 'model_failed' }))
    await vi.waitFor(() => expect(session.state.messages[sup].messages[0].relay).toEqual(failed.relay))
  })
})

describe('Bot timeline', () => {
  it('ignores replay and stale deltas, replacing the partial with exactly one final message', async () => {
    const user = msg('user-message', 8, 'user', [receipt('sending')])
    const messages = vi.spyOn(botApi, 'messages').mockResolvedValue(page([user]))
    await session.start(); session.watch(id)
    await session.latest(id)
    session.event(event('bot.message.receipt', 12, { message_id: user.id, receipt: receipt('read') }))
    session.event(event('bot.message.receipt', 9, { message_id: user.id, receipt: receipt('delivered') }))
    expect(session.state.messages[id].messages[0].receipts[0].state).toBe('read')
    const delta = (index: number, text: string) => event('bot.message.delta', 0, { message_id: 'reply', turn_no: 1, delta_index: index, text })
    session.event(delta(0, '局部')); session.event(delta(0, '重复')); session.event(delta(1, '回复'))
    expect(session.state.live[id].text).toBe('局部回复')
    expect(session.seq).toBe(12)
    const reply = { ...msg('reply', 13, 'bot:lead'), body: '最终回复' }
    messages.mockResolvedValue(page([user, reply], undefined, 15))
    session.event(event('bot.message.created', 14, { message_id: reply.id }))
    await vi.waitFor(() => expect(session.state.messages[id].messages.map((m) => m.body)).toEqual(['user-message', '最终回复']))
    expect(session.state.messages[id].messages[0].receipts[0].state).toBe('read')
    session.event(delta(2, '迟到'))
    expect(session.state.live[id]).toBeUndefined()
    expect(session.seq).toBe(14)
  })

  it('keeps opaque paging cursors and server order, even when seq goes backwards across parts', async () => {
    const older = { ...msg('legacy', 101, 'system'), legacy: true }
    const newer = msg('current', 80, 'bot:lead')
    const messages = vi.spyOn(botApi, 'messages').mockResolvedValueOnce(page([newer], 'older-token'))
      .mockResolvedValueOnce(page([older], 'more-token')).mockResolvedValue(page([newer], 'older-token'))
    await session.start()
    await session.page(id, 'latest')
    await session.page(id, 'earlier')
    expect(messages).toHaveBeenCalledWith(id, { before: 'older-token', around: undefined })
    expect(session.state.messages[id].next_before).toBe('more-token')
    expect(session.state.messages[id].messages.map((m) => m.id)).toEqual(['legacy', 'current'])
    messages.mockResolvedValue(page([older]))
    await session.page(id, 'around', older.id)
    expect(messages).toHaveBeenLastCalledWith(id, { around: older.id, before: undefined })
    await session.latest(id, true)
    expect(session.state.messages[id].around).toBe(older.id)
  })

  it('resumes live updates only when the anchored page contains the reached tail', async () => {
    const anchor = msg('anchor', 8, 'bot:lead')
    const tail = msg('tail', 9, 'bot:lead')
    const next = msg('next', 10, 'bot:lead')
    const messages = vi.spyOn(botApi, 'messages').mockResolvedValueOnce(page([anchor, tail], 'older'))
      .mockResolvedValue(page([tail, next], undefined, 10))
    await session.start()
    await session.page(id, 'around', anchor.id)
    session.resumeAtTail(id, 'not-loaded')
    expect(session.state.messages[id].around).toBe(anchor.id)
    expect(messages).toHaveBeenCalledTimes(1)
    session.resumeAtTail(id, tail.id)
    expect(session.state.messages[id].around).toBeUndefined()
    await vi.waitFor(() => expect(session.state.messages[id].messages.map((m) => m.id)).toEqual([anchor.id, tail.id, next.id]))
    expect(session.state.messages[id].next_before).toBe('older')
  })

  it('renders accepted sending state without exposing it to other conversations', async () => {
    vi.spyOn(botApi, 'messages').mockResolvedValue(page())
    vi.spyOn(botApi, 'send').mockResolvedValue({ conversation_id: id, message_id: 'accepted', seq: 8, receipt_state: 'sending', replayed: false })
    await session.start()
    await session.page(id, 'latest')
    const body = { client_message_id: 'draft', body: ' 原文 ', to: 'bot:lead' }
    await session.send('supervisor', body)
    expect(botApi.send).toHaveBeenCalledWith('supervisor', body)
    expect(session.state.messages[id].messages[0]).toMatchObject({ body: body.body, receipts: [expect.objectContaining({ state: 'sending' })] })
    expect(session.state.messages.supervisor).toBeUndefined()
  })

  it('deduplicates read markers and drops a partial on disconnect', async () => {
    vi.spyOn(botApi, 'read').mockResolvedValue({ conversation_id: id, read_seq: 12, unread_count: 0, last_seq: 18 })
    await session.start(); session.watch(id)
    await Promise.all([session.markRead(id, 12), session.markRead(id, 12)])
    await session.markRead(id, 11)
    expect(botApi.read).toHaveBeenCalledExactlyOnceWith(id, 12)
    session.event(event('bot.message.delta', 0, { message_id: 'draft', turn_no: 3, delta_index: 0, text: '部分' }))
    session.disconnected()
    expect(session.state.live).toEqual({})
    expect(session.seq).toBe(7)
  })
})
