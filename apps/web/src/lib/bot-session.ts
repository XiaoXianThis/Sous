import { useSyncExternalStore } from 'react'
import { ApiError, verifyWorkspaceIdentity } from './api'
import { botApi, type Bot, type BotAccepted, type BotConversation, type BotConversationDetail, type BotMessage, type BotMessagesPage, type BotPermissions, type BotQuotaPool, type BotReceipt, type BotSend, type BotTeamChange, type BotTeamState, type BotTodoChange, type BotTodoPage, type BotWorkWarning } from './bot-api'
import type { BotCollaboration, BotCollaborationChange, BotCollaborationDetail, BotCollaborationQueueChange, BotCollaborationQuestion } from './bot-api'
import { machineQuota, quotaPools, workWarnings } from './bot-work-view'
import type { Attachment, HubEvent } from './types'

interface Draft extends BotSend { attachmentViews?: Attachment[] }
interface LiveReply { id: string; from: string; turn: number; index: number; text: string; at: number }
interface Timeline extends BotMessagesPage {
  around?: string
  // Targeted reads for a parked timeline can be newer than the page it displays.
  receiptSeq?: ReadonlyMap<string, number>
}

const freshState = () => ({
  enabled: false,
  conversations: [] as BotConversation[],
  bots: {} as Record<string, Bot>,
  details: {} as Record<string, BotConversationDetail>,
  messages: {} as Record<string, Timeline>,
  teams: {} as Record<string, BotTeamState>,
  teamsWithResults: {} as Record<string, BotTeamState>,
  quotaPools: [] as BotQuotaPool[],
  warnings: {} as Record<string, BotWorkWarning[]>,
  permissions: {} as Record<string, BotPermissions>,
  live: {} as Record<string, LiveReply>,
  turns: {} as Record<string, number>,
  retryingTurns: {} as Record<string, number>,
  todos: undefined as BotTodoPage | undefined,
  stoppedAsks: {} as Record<string, Set<string>>,
  collaborations: [] as BotCollaboration[],
  collaborationDetails: {} as Record<string, BotCollaborationDetail>,
  collaborationQueues: {} as Record<string, number>,
  collaborationQuestions: {} as Record<string, BotCollaborationQuestion[]>,
  openQuestions: undefined as BotCollaborationQuestion[] | undefined,
})

export function isBotThinking(state: ReturnType<typeof freshState>, conversationId: string): boolean {
  const turn = state.turns[conversationId]
  return !!turn && state.retryingTurns[conversationId] !== turn &&
    !state.messages[conversationId]?.messages.some(({ model_failure }) => model_failure?.turn_no === turn && !!model_failure.retry_attempt)
}

const distinct = <T extends { id: string }>(items: T[]) => [...new Map(items.map((item) => [item.id, item])).values()]
const receiptStates = ['sending', 'undelivered', 'delivered', 'read', 'replied']

function withReceipt(message: BotMessage, receipt: BotReceipt): BotMessage {
  const previous = message.receipts.find((r) => r.recipient === receipt.recipient)
  if (previous && (receiptStates.indexOf(previous.state) > receiptStates.indexOf(receipt.state) || (previous.state === receipt.state && previous.session_lost && !receipt.session_lost))) return message
  return { ...message, receipts: [...message.receipts.filter((r) => r.recipient !== receipt.recipient), receipt] }
}

/** Uses the session's same-origin EventStream. HTTP watermarks never advance the replay cursor. */
export class BotSession {
  state = freshState()
  seq = 0
  private generation = 0
  private version = 0
  private listeners = new Set<() => void>()
  private jobs = new Map<string, { again: boolean; promise: Promise<void> }>()
  private receipts = new Map<string, Map<string, BotReceipt>>()
  private acceptedRetries = new Map<string, number>()
  private reading = new Map<string, number>()
  private readThrough = new Map<string, number>()
  private timelineRequest = new Map<string, number>()
  private watching = new Set<string>()

  subscribe = (listener: () => void) => {
    this.listeners.add(listener)
    return () => { this.listeners.delete(listener) }
  }
  snapshot = () => this.version
  private emit() { this.version++; for (const f of this.listeners) f() }

  reset() {
    this.generation++
    this.state = freshState()
    this.seq = 0
    this.jobs.clear(); this.receipts.clear(); this.acceptedRetries.clear(); this.reading.clear(); this.readThrough.clear(); this.timelineRequest.clear(); this.watching.clear()
    this.emit()
  }

  async start(): Promise<boolean> {
    this.reset()
    const generation = this.generation
    let first
    try { first = await botApi.conversations() }
    catch (e) {
      if (e instanceof ApiError && e.status === 404 && e.code === 'not_found') return false
      throw e
    }
    const [conversations, { bots }, todos] = await Promise.all([this.allConversations(first), botApi.bots(true), botApi.todos()])
    if (generation !== this.generation) return false
    this.seq = first.last_seq
    this.state.enabled = true
    this.state.conversations = conversations
    this.state.bots = Object.fromEntries(bots.map((bot) => [bot.id, bot]))
    this.state.todos = todos
    this.emit()
    return true
  }

  private async allConversations(first: Awaited<ReturnType<typeof botApi.conversations>>) {
    const all = [...first.conversations]
    for (let cursor = first.next_cursor; cursor;) {
      const page = await botApi.conversations({ cursor })
      all.push(...page.conversations)
      cursor = page.next_cursor
    }
    return distinct(all)
  }

  // Serialize reads per resource, then repeat if a WS change arrived while the read was in flight.
  private refresh(key: string, run: (alive: () => boolean) => Promise<void>, invalidate = false) {
    const existing = this.jobs.get(key)
    if (existing) {
      if (invalidate) existing.again = true
      return existing.promise
    }
    const generation = this.generation
    const alive = () => generation === this.generation
    const job = { again: false, promise: Promise.resolve() }
    job.promise = Promise.resolve().then(async () => {
      do {
        job.again = false
        await run(alive)
        if (alive()) this.emit()
      } while (alive() && job.again)
    }).finally(() => { if (alive()) this.jobs.delete(key) })
    this.jobs.set(key, job)
    return job.promise
  }

  list(invalidate = false) {
    return this.refresh('list', async (alive) => {
      const items = await this.allConversations(await botApi.conversations())
      if (alive()) this.state.conversations = items
    }, invalidate)
  }

  detail(id: string, invalidate = false) {
    return this.refresh(`detail:${id}`, async (alive) => {
      try {
        const result = await botApi.conversation(id)
        if (!alive()) return
        this.state.details[id] = result
        this.putBot(result.bot)
      } catch (e) {
        const old = this.state.details[id]
        if (alive() && (old?.agent || old?.conversation.agent)) {
          this.state.details[id] = { ...old, agent: undefined, conversation: { ...old.conversation, agent: undefined } }
          this.emit()
        }
        throw e
      }
    }, invalidate)
  }

  private putBot(bot: Bot) {
    const old = this.state.bots[bot.id]
    if (!old || (bot.profile_version >= old.profile_version && bot.perm_version >= old.perm_version)) this.state.bots[bot.id] = bot
  }

  profile(id: string, invalidate = false) {
    return this.refresh(`profile:${id}`, async (alive) => {
      const { bot } = await botApi.bot(id)
      if (alive()) this.putBot(bot)
    }, invalidate)
  }

  async saveProfile(id: string, data: Parameters<typeof botApi.updateBot>[1]) {
    const generation = this.generation
    const { bot } = await botApi.updateBot(id, data)
    if (generation === this.generation) { this.putBot(bot); this.emit() }
  }

  private putPermissions(id: string, permissions: BotPermissions) {
    const current = this.state.permissions[id]
    if (!current || permissions.version >= current.version) this.state.permissions[id] = permissions
  }

  permissions(id: string, invalidate = false) {
    return this.refresh(`permissions:${id}`, async (alive) => {
      const { permissions } = await botApi.permissions(id)
      if (alive()) this.putPermissions(id, permissions)
    }, invalidate)
  }

  async savePermissions(id: string, version: number, autoMerge: boolean) {
    const generation = this.generation
    await verifyWorkspaceIdentity()
    if (generation !== this.generation) return
    const { permissions } = await botApi.updatePermissions(id, { version, changes: { auto_merge: autoMerge } })
    if (generation === this.generation) { this.putPermissions(id, permissions); this.emit() }
  }

  team(id: string, invalidate = false) { return this.loadTeam(id, false, invalidate) }

  teamWithResults(id: string, invalidate = false) { return this.loadTeam(id, true, invalidate) }

  private loadTeam(id: string, includeFinished: boolean, invalidate: boolean) {
    const teams = includeFinished ? this.state.teamsWithResults : this.state.teams
    return this.refresh(`${includeFinished ? 'team-with-results' : 'team'}:${id}`, async (alive) => {
      try {
        const team = await botApi.team(id, includeFinished)
        if (alive()) teams[id] = { ...team, pools: quotaPools(team.pools), machine: machineQuota(team.machine) }
      } catch (e) {
        if (alive() && teams[id]) { delete teams[id]; this.emit() }
        throw e
      }
    }, invalidate)
  }

  quota(invalidate = false) {
    return this.refresh('quota', async (alive) => {
      const result = await botApi.quotaPools().catch(() => undefined)
      if (alive()) this.state.quotaPools = quotaPools(result?.pools)
    }, invalidate)
  }

  warnings(id: string, invalidate = false) {
    return this.refresh(`warnings:${id}`, async (alive) => {
      const warnings: BotWorkWarning[] = []
      let cursor: string | undefined
      const seen = new Set<string>()
      do {
        const result = await botApi.workWarnings(id, { cursor }).catch(() => undefined)
        if (!alive()) return
        if (!result) { this.state.warnings[id] = []; return }
        warnings.push(...workWarnings(result.warnings))
        cursor = result.next_cursor
        if (!cursor || seen.has(cursor)) break
        seen.add(cursor)
      } while (true)
      this.state.warnings[id] = distinct(warnings)
    }, invalidate)
  }

  todos(more = false, invalidate = false) {
    return this.refresh('todos', async (alive) => {
      const old = this.state.todos
      const cursor = more && !invalidate ? old?.next_cursor : undefined
      const page = await botApi.todos({ cursor })
      if (alive()) this.state.todos = cursor ? { ...page, todos: distinct([...(old?.todos ?? []), ...page.todos]) } : page
      // A changed list must be reread from the first page, even if a paging request was in flight.
      more = false
    }, invalidate)
  }

  watch(id: string) {
    this.watching.add(id)
    return () => { this.watching.delete(id) }
  }

  resumeAtTail(id: string, tail: string) {
    const page = this.state.messages[id]
    if (!page?.around || !page.messages.some((m) => m.id === tail)) return
    this.state.messages[id] = { ...page, around: undefined }
    this.emit()
    void this.latest(id, true).catch(() => {})
  }

  latest(id: string, invalidate = false) {
    return this.refresh(`messages:${id}`, async (alive) => {
      const request = this.timelineRequest.get(id)
      const page = await botApi.messages(id)
      if (!alive() || this.timelineRequest.get(id) !== request) return
      const old = this.state.messages[id]
      if (old?.around) {
        this.setPage(id, { ...old, ...this.projectReceipts(old, old.messages, page),
          // Source question events cover the whole conversation, not just this page.
          question_events: page.last_seq >= old.last_seq ? page.question_events ?? old.question_events : old.question_events,
          last_seq: Math.max(old.last_seq, page.last_seq),
        })
      } else {
        const first = page.messages[0]?.id
        const prefix = old?.messages.findIndex((m) => m.id === first) ?? -1
        const pending = old?.messages.filter((m) => m.seq > page.last_seq) ?? []
        const messages = distinct([...(prefix > 0 ? old!.messages.slice(0, prefix) : []), ...page.messages, ...pending.filter((m) => !page.messages.some((v) => v.id === m.id))])
        this.setPage(id, { ...page, ...this.projectReceipts(old, messages, page),
          next_before: prefix > 0 ? old?.next_before : page.next_before,
        })
      }
      // A transfer marker can be at the tail while its original is far back in
      // the loaded history. Only reread originals named by an authoritative marker.
      const loaded = this.state.messages[id].messages
      const present = new Set(page.messages.map((m) => m.id))
      const originals = new Set(page.messages.flatMap(({ handoff }) =>
        handoff?.by === 'sup' && handoff.target_conversation_id && handoff.original_message_id ? [handoff.original_message_id] : []))
      for (const m of loaded) {
        if (!m.relay && !present.has(m.id) && originals.has(m.id)) void this.refreshRelay(id, m.id).catch(() => {})
      }
    }, invalidate)
  }

  async page(id: string, mode: 'around' | 'earlier' | 'latest', anchor?: string) {
    const generation = this.generation
    const request = (this.timelineRequest.get(id) ?? 0) + 1
    this.timelineRequest.set(id, request)
    const before = mode === 'earlier' ? this.state.messages[id]?.next_before : undefined
    if (mode === 'earlier' && !before) return
    const around = mode === 'around' ? anchor : undefined
    const page = await botApi.messages(id, { before, around })
    if (generation !== this.generation || request !== this.timelineRequest.get(id)) return
    const old = this.state.messages[id]
    const messages = before ? distinct([...page.messages, ...(old?.messages ?? [])]) : page.messages
    this.setPage(id, { ...page, around: around ?? (before ? old?.around : undefined), ...this.projectReceipts(old, messages, page) })
    this.emit()
    if (page.last_seq < this.seq || (before && !this.state.messages[id].around)) void this.latest(id, true).catch(() => {})
  }

  private refreshAsk(id: string, message: string) {
    return this.refresh(`ask:${id}:${message}`, async (alive) => {
      const page = await botApi.messages(id, { around: message })
      if (!alive()) return
      const current = this.state.messages[id]
      const ask = page.messages.find((m) => m.id === message && m.kind === 'ask')
      if (!current || (!ask?.expired_outcome && !ask?.closed_reason)) return
      this.setPage(id, { ...current, messages: current.messages.map((m) => m.id === message ? {
        ...m, expired_outcome: ask.expired_outcome, closed_reason: ask.closed_reason,
      } : m) })
    }, true)
  }

  private projectReceipts(old: Timeline | undefined, rows: BotMessage[], page: BotMessagesPage) {
    const prior = new Map(old?.messages.map((m) => [m.id, m]))
    const incoming = new Map(page.messages.map((m) => [m.id, m]))
    const receiptSeq = new Map<string, number>()
    const messages = rows.map((row) => {
      const previous = prior.get(row.id)
      const next = incoming.get(row.id)
      const seen = old?.receiptSeq?.get(row.id) ?? old?.last_seq ?? 0
      const useIncoming = !!next && (!previous || page.last_seq >= seen)
      receiptSeq.set(row.id, useIncoming ? page.last_seq : seen)
      if (!previous || (!next && previous === row)) return row
      const update = useIncoming ? next : undefined
      const currentRelay = previous.relay
      const relay = currentRelay?.state === 'replied' && currentRelay.reply_message_id &&
        (update?.relay?.state !== 'replied' || !update.relay.reply_message_id) ? currentRelay : update?.relay ?? currentRelay
      // The same message can be read by both the tail refresh and the targeted
      // turn refresh. A newer snapshot with no failure clears the waiting state.
      const model_failure = update && (!update.model_failure || update.model_failure.turn_no >= (previous.model_failure?.turn_no ?? 0))
        ? update.model_failure : previous.model_failure
      return (update?.receipts ?? []).reduce(withReceipt, { ...row, receipts: previous.receipts, relay, model_failure })
    })
    return { messages, receiptSeq }
  }

  private refreshRelay(id: string, message: string) {
    return this.refresh(`relay:${id}:${message}`, async (alive) => {
      const page = await botApi.messages(id, { around: message })
      const current = this.state.messages[id]
      const target = page.messages.find((m) => m.id === message)
      if (!alive() || !current || !target?.relay || !current.messages.some((m) => m.id === message)) return
      this.setPage(id, { ...current, ...this.projectReceipts(current, current.messages, { ...page, messages: [target] }) })
    }, true)
  }

  private invalidateRelays(lead?: string) {
    for (const id of this.watching) {
      if (id === lead) continue
      for (const m of this.state.messages[id]?.messages ?? []) {
        if (m.relay && m.relay.state !== 'replied' && (!lead || m.relay.conversation_id === lead)) {
          void this.refreshRelay(id, m.id).catch(() => {})
        }
      }
    }
  }

  private setPage(id: string, page: Timeline) {
    this.state.messages[id] = { ...page, messages: page.messages.map((message) => {
      if (this.state.live[id]?.id === message.id) delete this.state.live[id]
      const receipts = this.receipts.get(message.id)
      for (const receipt of receipts?.values() ?? []) message = withReceipt(message, receipt)
      if (message.model_failure?.retryable && this.acceptedRetries.get(message.id) === message.model_failure.turn_no) {
        return { ...message, model_failure: undefined }
      }
      return message
    }) }
  }

  async send(id: string, { attachmentViews, ...body }: Draft): Promise<BotAccepted> {
    const generation = this.generation
    const accepted = await botApi.send(id, body)
    if (generation !== this.generation) return accepted
    const target = accepted.conversation_id
    const c = this.state.conversations.find((row) => row.id === target) ?? this.state.details[target]?.conversation
    const current = this.state.messages[target]
    if (c && current && !body.to?.startsWith('agent:') && !current.around && !accepted.replayed && !current.messages.some((m) => m.id === accepted.message_id)) {
      const recipient = `bot:${c.bot_id}`
      const m: BotMessage = { id: accepted.message_id, seq: accepted.seq, conversation_id: target, from: 'user', to: [recipient], copies: [],
        kind: 'chat', authority: 'instruction', body: body.body, attachments: attachmentViews ?? [], refs: [], reply_to_id: body.reply_to_id,
        about: [], urgent: false, wait: false, presentation: 'bubble', legacy: false,
        receipts: [{ recipient, authority: 'instruction', state: accepted.receipt_state }], created_at: Date.now(), client_message_id: body.client_message_id }
      const insert = current.messages.findIndex((message) => !message.legacy && message.seq > m.seq)
      const messages = [...current.messages]
      messages.splice(insert < 0 ? messages.length : insert, 0, m)
      this.setPage(target, { ...current, messages })
      this.emit()
    }
    if (this.watching.has(target)) void this.latest(target, true).catch(() => {})
    return accepted
  }

  private refreshModelFailure(id: string, anchor: string, onlyAnchor = false) {
    return this.refresh(`model-failure:${id}:${anchor}`, async (alive) => {
      const current = this.state.messages[id]
      const page = await botApi.messages(id, { around: anchor })
      const loaded = this.state.messages[id]
      if (!alive() || !loaded || loaded.around !== current?.around) return
      const projection = onlyAnchor ? { ...page, messages: page.messages.filter((m) => m.id === anchor) } : page
      this.setPage(id, { ...loaded, ...this.projectReceipts(loaded, loaded.messages, projection) })
    }, true)
  }

  async retryMessage(id: string, message: string, turnNo: number) {
    const generation = this.generation
    try {
      const accepted = await botApi.retryMessage(id, message, turnNo)
      if (accepted.turn_no !== turnNo) throw new Error('重试未确认')
      if (generation !== this.generation) return
      this.acceptedRetries.set(message, Math.max(this.acceptedRetries.get(message) ?? 0, turnNo))
      if (this.acceptedRetries.size > 1000) this.acceptedRetries.delete(this.acceptedRetries.keys().next().value!)
      const page = this.state.messages[id]
      if (page) { this.setPage(id, page); this.emit() }
    } finally {
      if (generation === this.generation) void this.refreshModelFailure(id, message, true).catch(() => {})
    }
  }

  async markRead(id: string, seq: number) {
    if (!seq || Math.max(this.readThrough.get(id) ?? 0, this.reading.get(id) ?? 0) >= seq) return
    const generation = this.generation
    this.reading.set(id, seq)
    try {
      const read = await botApi.read(id, seq)
      if (generation !== this.generation) return
      this.readThrough.set(id, Math.max(this.readThrough.get(id) ?? 0, read.read_seq))
      void this.list(true).catch(() => {})
    } finally {
      if (generation === this.generation && this.reading.get(id) === seq) this.reading.delete(id)
    }
  }

  disconnected() {
    this.state.live = {}
    this.state.turns = {}
    this.emit()
  }

  collaborations(invalidate = false) {
    return this.refresh('collaborations', async (alive) => {
      const { items } = await botApi.collaborations()
      if (alive()) this.state.collaborations = items
    }, invalidate)
  }

  collaboration(id: string, invalidate = false) {
    return this.refresh(`collaboration:${id}`, async (alive) => {
      const result = await botApi.collaboration(id)
      if (alive()) this.state.collaborationDetails[id] = result
    }, invalidate)
  }

  async stopCollaboration(id: string) {
    const generation = this.generation
    await botApi.stopCollaboration(id)
    if (generation !== this.generation) return
    // Reread even if the WS invalidation is delayed or missed. The thread
    // stays active until its authoritative detail snapshot reports otherwise.
    void this.collaborations(true).catch(() => {})
    await this.collaboration(id, true)
  }

  collaborationQuestions(id: string, invalidate = false) {
    return this.refresh(`collaboration-questions:${id}`, async (alive) => {
      const { items } = await botApi.collaborationQuestions(id)
      if (alive()) this.state.collaborationQuestions[id] = items
    }, invalidate)
  }

  openQuestions(invalidate = false) {
    return this.refresh('open-questions', async (alive) => {
      const { items } = await botApi.openQuestions()
      if (alive()) this.state.openQuestions = items
    }, invalidate)
  }

  collaborationQueue(id: string, invalidate = false) {
    return this.refresh(`collaboration-queue:${id}`, async (alive) => {
      const { total } = await botApi.collaborationQueue(id)
      if (alive()) this.state.collaborationQueues[id] = total
    }, invalidate)
  }

  reconnected() {
    const pending = [this.list(true), this.todos(false, true), this.quota(true), ...Object.keys(this.state.teams).map((id) => this.team(id, true)),
      ...Object.keys(this.state.warnings).map((id) => this.warnings(id, true)),
      ...Object.keys(this.state.teamsWithResults).map((id) => this.teamWithResults(id, true)),
      ...Object.keys(this.state.permissions).map((id) => this.permissions(id, true)),
      this.collaborations(true), this.openQuestions(true),
      ...Object.keys(this.state.collaborationDetails).map((id) => this.collaboration(id, true)),
      ...Object.keys(this.state.collaborationQuestions).map((id) => this.collaborationQuestions(id, true)),
      ...Object.keys(this.state.collaborationQueues).map((id) => this.collaborationQueue(id, true)),
      ...Object.keys(this.state.bots).map((id) => this.profile(id, true)),
      ...[...this.watching].flatMap((id) => [this.latest(id, true), this.detail(id, true)])]
    void Promise.allSettled(pending)
    this.invalidateRelays()
  }

  private invalidateTeams(id: string, load: (promise: Promise<void>) => void) {
    if (this.state.teams[id] || this.jobs.has(`team:${id}`)) load(this.team(id, true))
    if (this.state.teamsWithResults[id] || this.jobs.has(`team-with-results:${id}`)) load(this.teamWithResults(id, true))
  }

  event(ev: HubEvent) {
    if (!this.state.enabled) return
    if (ev.seq > 0) {
      if (ev.seq <= this.seq) return
      this.seq = ev.seq
    }
    const p = ev.payload
    if (!p || !ev.type.startsWith('bot.')) return
    const id: string = p.conversation_id
    const ignore = (promise: Promise<void>) => { void promise.catch(() => {}) }
    switch (ev.type) {
      case 'bot.collaboration.changed': {
        const { collaboration_id: cid } = p as BotCollaborationChange
        if (!cid) break
        ignore(this.collaborations(true))
        if (this.state.openQuestions || this.jobs.has('open-questions')) ignore(this.openQuestions(true))
        if (this.state.collaborationDetails[cid] || this.jobs.has(`collaboration:${cid}`)) ignore(this.collaboration(cid, true))
        if (this.state.collaborationQuestions[cid] || this.jobs.has(`collaboration-questions:${cid}`)) ignore(this.collaborationQuestions(cid, true))
        break
      }
      case 'bot.collaboration.question.changed':
        ignore(this.openQuestions(true))
        if (id && (this.watching.has(id) || this.state.messages[id])) ignore(this.latest(id, true))
        break
      case 'bot.collaboration.queue.changed': {
        const { bot_id: bot } = p as BotCollaborationQueueChange
        if (bot && (bot in this.state.collaborationQueues || this.jobs.has(`collaboration-queue:${bot}`))) ignore(this.collaborationQueue(bot, true))
        break
      }
      case 'bot.changed':
        ignore(this.profile(p.bot_id, true)); ignore(this.list(true))
        if (this.state.permissions[p.bot_id] || this.jobs.has(`permissions:${p.bot_id}`)) ignore(this.permissions(p.bot_id, true))
        this.invalidateTeams(p.bot_id, ignore)
        break
      case 'bot.conversation.changed':
        ignore(this.list(true))
        if (this.watching.has(id) || this.state.details[id]) ignore(this.detail(id, true))
        if (p.parent_id && this.state.details[p.parent_id]) ignore(this.detail(p.parent_id, true))
        break
      case 'bot.message.created':
        ignore(this.list(true))
        if (p.kind === 'ask' && (this.state.openQuestions || this.jobs.has('open-questions'))) ignore(this.openQuestions(true))
        if (this.watching.has(id)) ignore(this.latest(id, true))
        if (id) this.invalidateRelays(id)
        break
      case 'bot.message.receipt': {
        const page = this.state.messages[id]
        if (page || this.watching.has(id)) {
          const byRecipient = this.receipts.get(p.message_id) ?? new Map<string, BotReceipt>()
          byRecipient.set(p.receipt.recipient, p.receipt)
          this.receipts.set(p.message_id, byRecipient)
          if (this.receipts.size > 1000) this.receipts.delete(this.receipts.keys().next().value!)
          if (page) this.setPage(id, page)
          this.emit()
        }
        break
      }
      case 'bot.conversation.read':
        this.readThrough.set(id, Math.max(this.readThrough.get(id) ?? 0, p.read_seq))
        this.state.conversations = this.state.conversations.map((c) => c.id === id ? { ...c, unread_count: p.unread_count } : c)
        this.emit(); ignore(this.list(true))
        break
      case 'bot.message.delta': {
        if (this.state.messages[id]?.messages.some((m) => m.id === p.message_id)) break
        const last = this.state.live[id]
        if (last && p.turn_no < last.turn) break
        const prefix = last?.id === p.message_id ? last : undefined
        // After reconnect, an incomplete stream waits for the saved message.
        if (p.delta_index !== (prefix ? prefix.index + 1 : 0)) break
        this.state.live[id] = { id: p.message_id, from: `bot:${p.bot_id}`, turn: p.turn_no, index: p.delta_index, text: (prefix?.text ?? '') + p.text, at: ev.ts }
        if (this.watching.has(id)) this.emit()
        break
      }
      case 'bot.team.changed': {
        const change = p as BotTeamChange
        this.invalidateTeams(change.bot_id, ignore)
        if (id && (this.watching.has(id) || this.state.details[id] || this.jobs.has(`detail:${id}`))) ignore(this.detail(id, true))
        // Delivery transitions may identify the task rather than its thread.
        if (change.task_id) {
          for (const [conversationId, detail] of Object.entries(this.state.details)) {
            if (conversationId !== id && (detail.agent ?? detail.conversation.agent)?.task_id === change.task_id) {
              ignore(this.detail(conversationId, true))
            }
          }
        }
        ignore(this.list(true))
        break
      }
      case 'bot.quota.changed':
        ignore(this.quota(true))
        for (const botId of Object.keys(this.state.bots)) this.invalidateTeams(botId, ignore)
        break
      case 'bot.work.warning.changed':
        if (this.state.warnings[p.bot_id] || this.jobs.has(`warnings:${p.bot_id}`)) ignore(this.warnings(p.bot_id, true))
        break
      case 'bot.todo.changed': {
        const change = p as BotTodoChange
        if (change.kind === 'ask' && (this.state.openQuestions || this.jobs.has('open-questions'))) ignore(this.openQuestions(true))
        if (change.action === 'remove') {
          const page = this.state.todos
          if (page) this.state.todos = { ...page, todos: page.todos.filter((todo) => todo.id !== change.todo_id) }
          const message = change.message_id
          if (change.kind === 'ask' && id && message) {
            if (change.reason_code === 'stopped') (this.state.stoppedAsks[id] ??= new Set()).add(message)
            if (this.state.messages[id]?.messages.some((m) => m.id === message)) ignore(this.refreshAsk(id, message))
            else if (this.watching.has(id)) ignore(this.latest(id, true))
          }
          this.emit()
        }
        ignore(this.todos(false, true))
        if (change.kind === 'blocked_work' || change.kind === 'blocked_change') {
          ignore(this.list(true))
          const botId = this.state.conversations.find((row) => row.id === id)?.bot_id ?? this.state.details[id]?.conversation.bot_id
          if (botId) this.invalidateTeams(botId, ignore)
        }
        break
      }
      case 'bot.turn.state': {
        // The relay receipt on the supervisor's message is a projection of
        // the lead's reply or failure, not of the supervisor's own inbox.
        if (id) this.invalidateRelays(id)
        const page = this.state.messages[id]
        if (this.watching.has(id) && (p.state === 'resumed' || p.reason_code === 'model_failed' || p.reason_code === 'model_limit' || p.reason_code === 'model_unconfirmed' || p.reason_code === 'tool_arguments' ||
          page?.messages.some((m) => m.model_failure))) {
          if (page?.around) ignore(this.refreshModelFailure(id, page.around))
          else if (p.state === 'started' || p.state === 'retrying' || p.state === 'resumed') ignore(this.latest(id, true))
        }
        if ((this.state.turns[id] ?? 0) > p.turn_no) break
        if (p.state === 'started' || p.state === 'retrying' || p.state === 'resumed') {
          this.state.turns[id] = p.turn_no
          if (p.state === 'retrying') this.state.retryingTurns[id] = p.turn_no
          else delete this.state.retryingTurns[id]
        } else {
          delete this.state.turns[id]
          delete this.state.retryingTurns[id]
          const generation = this.generation
          const finish = () => {
            if (generation === this.generation && this.state.live[id]?.turn <= p.turn_no) {
              delete this.state.live[id]; this.emit()
            }
          }
          if (this.watching.has(id)) void this.latest(id, true).then(finish, finish)
          else finish()
        }
        this.emit()
        break
      }
    }
  }
}

export const botSession = new BotSession()
export function useBotSession() {
  useSyncExternalStore(botSession.subscribe, botSession.snapshot)
  return botSession.state
}
