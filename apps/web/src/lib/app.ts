// Application state, shared by the components. The state objects are plain and
// mutable; every change calls emit() and subscribed components re-render.
import { useSyncExternalStore } from 'react'
import { api } from './api'
import { applyLive, seedLive, type Live } from './live'
import { applyEvent, emptyState, mergeHistory, sortThreads, type ChatState } from './reduce'
import { runFromHistory } from './runs'
import { home, parseRoute, routeHash, type Route } from './route'
import { EventStream, type StreamStatus } from './stream'
import type { HubEvent, Inbox, Mention, MessageContext, Overview, Run, Thread } from './types'
import { notify } from './desktop-bridge'
import { firstText } from './chat-view'
import { conversationMuted } from './prefs'
import { resetHelpers } from './helper-tasks'
import { botSession } from './bot-session'

/** A mutable state object plus a version subscribers watch. */
export class Store<T extends object> {
  readonly state: T
  private listeners = new Set<() => void>()
  private version = 0

  constructor(initial: T) {
    this.state = initial
  }

  subscribe = (listener: () => void) => {
    this.listeners.add(listener)
    return () => {
      this.listeners.delete(listener)
    }
  }

  private snapshot = () => this.version

  /** Tells subscribers that the state changed; React batches the renders. */
  emit() {
    this.version++
    for (const listener of this.listeners) listener()
  }

  use(): T {
    useSyncExternalStore(this.subscribe, this.snapshot)
    return this.state
  }
}

export const chat = new Store<ChatState>(emptyState())

interface UIState {
  notesOpen: boolean
  noteSend: string[]
  status: StreamStatus
  current: string
  loaded: Record<string, boolean>
  error: string
  /** The workbench filter and the sheet on top of it. */
  route: Route
  /** The chat panel is open (desktop) or the chat tab is shown (phone). */
  chatOpen: boolean
  /** The settings tab open in the full-screen settings, or ''. */
  settings: string
  /** Phone: which bottom tab is shown. */
  tab: 'chat' | 'work'
  /** The workbench context sent with the next message; cleared by the user. */
  dropContext: boolean
  /** The Run whose detail sheet is open, '' when none. */
  runSheet: string
  /** The project a new task is being created in, '' when none. */
  newTask: string
  /** The chat shown in each project's chat panel, by project id. */
  projectThread: Record<string, string>
  /** A project whose dialog should open (a link to its chat); '' when none. */
  openProject: string
  /** Whether the project dialog should open directly in chat. */
  openProjectChat: boolean
  /** A topic to show expanded in the chat (a push link the user followed); '' when none. */
  openTopic: string
  /** A topic to bring into view, folded, with a short highlight (one a message just started); '' when none. */
  revealTopic: string
  /** The meeting shown in the chat column, '' when none. */
  meeting: string
  /** The message a minutes citation asked to show; 0 when none. */
  meetingSeq: number
  /** The model was just chosen on the welcome page: the chat greets the user. */
  greet: boolean
}

export const ui = new Store<UIState>({
  notesOpen: false,
  noteSend: [],
  status: 'connecting',
  current: '',
  loaded: {},
  error: '',
  route: { ...home },
  chatOpen: true,
  settings: '',
  tab: 'chat',
  dropContext: false,
  runSheet: '',
  newTask: '',
  projectThread: {},
  openProject: '',
  openProjectChat: false,
  openTopic: '',
  revealTopic: '',
  meeting: '',
  meetingSeq: 0,
  greet: false,
})

interface WBState {
  /** Everything the workbench draws; reloaded when tasks, machines or approvals change. */
  data: Overview | null
  inbox: Inbox | null
  /** Live activities of running Runs, by id. */
  live: Live
  error: string
}

export const wb = new Store<WBState>({ data: null, inbox: null, live: {}, error: '' })

export const useChat = () => chat.use()
export const useUi = () => ui.use()
export const useWb = () => wb.use()

let overviewLoading: Promise<void> | null = null
export function loadOverview(): Promise<void> {
  overviewLoading ??= api
    .overview()
    .then((d) => {
      wb.state.data = d
      wb.state.error = ''
      pruneLive(d.runs)
      wb.emit()
      void seedLogs(d.runs)
    })
    .catch((e) => {
      wb.state.error = (e as Error).message
      wb.emit()
    })
    .finally(() => (overviewLoading = null))
  return overviewLoading
}

let inboxLoading: Promise<void> | null = null
export function loadInbox(): Promise<void> {
  inboxLoading ??= api
    .inbox()
    .then((d) => {
      wb.state.inbox = d
      wb.emit()
    })
    .catch(() => {})
    .finally(() => (inboxLoading = null))
  return inboxLoading
}

/** Drops feeds for Runs that are no longer active, keeping the open one. */
function pruneLive(runs: Run[]) {
  const keep = new Set(runs.map((r) => r.id))
  for (const id of Object.keys(wb.state.live)) {
    if (!keep.has(id) && id !== ui.state.runSheet) delete wb.state.live[id]
  }
  const ids = Object.keys(wb.state.live)
  for (const id of ids.slice(0, Math.max(0, ids.length - 50))) {
    if (id !== ui.state.runSheet) delete wb.state.live[id]
  }
}

const seeded = new Set<string>()

/** Shows the last lines of a running Run after a reload; the log has no thinking. */
async function seedLogs(runs: Run[]) {
  for (const r of runs) {
    if (r.status !== 'running' || seeded.has(r.id) || (wb.state.live[r.id]?.length ?? 0) > 0) continue
    seeded.add(r.id)
    try {
      seedLive(wb.state.live, r.id, await api.runText(r.id, 'log'))
      wb.emit()
    } catch {
      // The live stream still fills the card; a missing log is not an error.
    }
  }
}

export function openSupervisorSettings() {
  ui.state.settings = 'model'
  ui.emit()
}

/** Shows a page of the workbench and records it in the URL. */
let sheetFocus: HTMLElement | null = null

export function go(r: Route) {
  const wasSheet = ui.state.route.view === 'task' || ui.state.route.view === 'project'
  const isSheet = r.view === 'task' || r.view === 'project'
  if (!wasSheet && isSheet && typeof document !== 'undefined') sheetFocus = document.activeElement as HTMLElement
  ui.state.route = { ...r }
  ui.state.tab = 'work'
  ui.state.dropContext = false
  ui.emit()
  const h = routeHash(r)
  if (location.hash !== h) history.pushState(isSheet ? { sheet: true } : null, '', h)
  if (wasSheet && !isSheet) restoreSheetFocus()
}

/** Closes the sheet on top: back when it was opened from the workbench. */
export function closeSheet() {
  if (history.state?.sheet) {
    history.back()
    return
  }
  ui.state.route = { ...home }
  ui.state.tab = 'work'
  history.replaceState(null, '', routeHash(ui.state.route))
  ui.emit()
  restoreSheetFocus()
}

function restoreSheetFocus() {
  const el = sheetFocus
  sheetFocus = null
  if (el && typeof el.focus === 'function') requestAnimationFrame(() => el.focus())
}

/** The project or task the user is looking at, sent with a message. */
export function currentContext(): MessageContext | undefined {
  if (ui.state.dropContext) return undefined
  if (ui.state.route.view === 'task' && ui.state.route.id) return { task_id: ui.state.route.id }
  if (ui.state.route.view === 'project' && ui.state.route.id) return { project_id: ui.state.route.id }
  return undefined
}

let stream: EventStream | null = null

/** Listeners for every live event (the dispatch page animates them). */
const hubListeners = new Set<(ev: HubEvent) => void>()

/** Calls fn with each live event from the Hub until the returned function is called. */
export function onHubEvent(fn: (ev: HubEvent) => void): () => void {
  hubListeners.add(fn)
  return () => {
    hubListeners.delete(fn)
  }
}

export async function startSession(onLoggedOut: () => void) {
  stream?.stop()
  stream = null
  const bot = await botSession.start()
  if (bot) {
    Object.assign(chat.state, emptyState(), { lastSeq: botSession.seq })
    ui.state.current = ''
  } else {
    const { threads } = await api.threads()
    chat.state.threads = sortThreads(threads)
    if (!ui.state.current || !threads.some((t) => t.id === ui.state.current)) ui.state.current = threads[0]?.id ?? ''
    // Establish the history cursor before opening the live stream.
    if (ui.state.current) await openThread(ui.state.current)
  }
  chat.emit()
  ui.emit()
  const feed = liveFeed()
  let wasOffline = false
  stream = new EventStream(
    () => bot ? botSession.seq : chat.state.lastSeq,
    (ev) => {
      if (bot) {
        botSession.event(ev)
        if (ev.type.startsWith('bot.')) {
          for (const fn of hubListeners) fn(ev)
          return
        }
      }
      feed(ev)
      for (const fn of hubListeners) fn(ev)
      if (applyEvent(chat.state, ev) && !bot) maybeNotify(ev)
      chat.emit()
      wb.emit()
    },
    (s) => {
      if (bot && s === 'offline') { wasOffline = true; botSession.disconnected() }
      if (bot && s === 'online' && wasOffline) { wasOffline = false; botSession.reconnected() }
      ui.state.status = s
      ui.emit()
    },
    onLoggedOut,
  )
  stream.start()
}

/** Buffers streaming activity so token chunks do not re-render the grid. */
function liveFeed() {
  let buf: HubEvent[] = []
  let timer: ReturnType<typeof setTimeout> | null = null
  const flush = () => {
    timer = null
    const events = buf
    buf = []
    for (const ev of events) applyLive(wb.state.live, ev)
    wb.emit()
  }
  return (ev: HubEvent) => {
    if (ev.type !== 'run.output' && ev.type !== 'run.update') return
    buf.push(ev)
    if (!timer) timer = setTimeout(flush, 100)
  }
}

export function stopSession() {
  stream?.stop()
  stream = null
  botSession.reset()
  Object.assign(chat.state, emptyState())
  ui.state.loaded = {}
  ui.state.current = ''
  ui.state.runSheet = ''
  ui.state.newTask = ''
  ui.state.projectThread = {}
  for (const k of Object.keys(projectLoads)) delete projectLoads[k]
  wb.state.data = null
  wb.state.live = {}
  wb.state.inbox = null
  seeded.clear()
  resetHelpers()
  chat.emit()
  ui.emit()
  wb.emit()
}

/** Shows a thread: a general one in the chat column, a project chat in its project's dialog. */
export async function openThread(id: string) {
  if (botSession.state.enabled) return
  let t = chat.state.threads.find((x) => x.id === id)
  if (!t) {
    try {
      t = await api.thread(id)
      addThread(t)
    } catch {
      return
    }
  }
  if (t.project_id) {
    ui.state.projectThread[t.project_id] = id
    ui.state.openProject = t.project_id
  } else {
    ui.state.current = id
  }
  ui.emit()
  await loadThread(id)
}

function addThread(t: Thread) {
  if (!chat.state.threads.some((x) => x.id === t.id)) chat.state.threads.push(t)
  sortThreads(chat.state.threads)
  chat.emit()
}

/** Loads a thread's history and Runs once. */
const loadingThreads = new Map<string, Promise<void>>()

export function loadThread(id: string): Promise<void> {
  if (botSession.state.enabled) return Promise.resolve()
  const pending = loadingThreads.get(id)
  if (pending) return pending
  const loading = loadThreadHistory(id).finally(() => loadingThreads.delete(id))
  loadingThreads.set(id, loading)
  return loading
}

async function loadThreadHistory(id: string) {
  if (!id || ui.state.loaded[id]) return
  const [page, { runs }] = await Promise.all([api.messages(id), api.runs(id)])
  mergeHistory(chat.state, id, page.messages)
  if (chat.state.lastSeq === 0) chat.state.lastSeq = page.last_seq
  for (const run of runs) {
    if (!chat.state.runs[run.id]) {
      // Summaries lack run.queued's sequence. Place them beside the nearest
      // loaded message until their process is opened and supplies the exact seq.
      const next = page.messages.find((m) => m.created_at >= run.created_at)
      const seq = next ? next.seq - 0.5 : (page.messages.at(-1)?.seq ?? 0) + 0.5
      chat.state.runs[run.id] = { ...runFromHistory(run, [], []), seq, historyLoaded: false }
    }
  }
  chat.emit()
  // Completed runs need only their summary until someone opens their process.
  // Restore approvals and activity for live runs without downloading old logs.
  const pending = runs.filter((r) => (r.status === 'running' || r.status === 'queued') && !chat.state.runs[r.id].historyLoaded)
  await Promise.all(Array.from({ length: Math.min(2, pending.length) }, async () => {
    for (;;) {
      const run = pending.shift()
      if (!run) return
      await loadRunHistory(run.id)
    }
  }))
  ui.state.loaded[id] = true
  chat.emit()
  ui.emit()
}

const loadingRuns = new Map<string, Promise<void>>()

export function loadRunHistory(id: string): Promise<void> {
  if (chat.state.runs[id]?.historyLoaded) return Promise.resolve()
  const pending = loadingRuns.get(id)
  if (pending) return pending
  const loading = api.run(id).then((d) => {
    chat.state.runs[id] = runFromHistory(d.run, d.events, d.approvals)
    chat.emit()
  }).finally(() => loadingRuns.delete(id))
  loadingRuns.set(id, loading)
  return loading
}

export async function newThread() {
  const t = await api.createThread('新对话')
  addThread(t)
  ui.state.loaded[t.id] = true
  ui.state.current = t.id
  ui.emit()
  return t
}

/** Sends in the main chat column; returns the message's topic. */
export async function send(content: string, attachments?: string[], mentions?: Mention[], topicId = '', noteIds?: string[]): Promise<string> {
  const context = withMentions(currentContext(), mentions)
  const r = await api.send(ui.state.current, content, noteIds?.length ? { ...context, note_ids: noteIds } : context, attachments, topicId)
  return r.topic_id
}

/** Shows a topic in the chat column: its thread, expanded. */
export async function openTopic(id: string) {
  if (botSession.state.enabled) return
  let thread = ''
  for (const [tid, msgs] of Object.entries(chat.state.messages)) {
    if (msgs.some((m) => m.topic_id === id)) thread = tid
  }
  if (!thread) {
    try {
      thread = (await api.topic(id)).thread_id
    } catch {
      return
    }
  }
  ui.state.openTopic = id
  await openThread(thread)
}

/** Opens a project's dialog on the workbench (an @ reference in a message). */
export function showProject(id: string, chat = false) {
  ui.state.openProject = id
  ui.state.openProjectChat = chat
  ui.state.tab = 'work'
  ui.emit()
}

/** Adds the projects referenced with @ to a message's context. */
export function withMentions(context: MessageContext | undefined, mentions: Mention[] | undefined): MessageContext | undefined {
  if (!mentions?.length) return context
  return { ...context, mentions }
}

/** Loads a project's chats and shows the latest one (none until the first message). */
const projectLoads: Record<string, Promise<void>> = {}
export function loadProjectThreads(projectId: string): Promise<void> {
  projectLoads[projectId] ??= api.threads(projectId).then(async ({ threads }) => {
    for (const t of threads) addThread(t)
    if (!ui.state.projectThread[projectId] && threads[0]) {
      ui.state.projectThread[projectId] = threads[0].id
      ui.emit()
    }
    await loadThread(ui.state.projectThread[projectId] ?? '')
  }).catch(() => {
    delete projectLoads[projectId]
  })
  return projectLoads[projectId]
}

export async function pickProjectThread(projectId: string, id: string) {
  ui.state.projectThread[projectId] = id
  ui.emit()
  await loadThread(id)
}

/** Starts a fresh chat in a project. */
export async function newProjectThread(projectId: string, title: string) {
  const t = await api.createThread(title, projectId)
  addThread(t)
  ui.state.loaded[t.id] = true
  ui.state.projectThread[projectId] = t.id
  ui.emit()
  return t
}

/** Sends in a project's chat, creating it on the first message. */
export async function sendToProject(projectId: string, title: string, content: string, context?: MessageContext, attachments?: string[], mentions?: Mention[], topicId = '', noteIds?: string[]): Promise<string> {
  if (!ui.state.projectThread[projectId]) await loadProjectThreads(projectId)
  let id = ui.state.projectThread[projectId]
  if (!id) id = (await newProjectThread(projectId, title)).id
  const ctx = withMentions(context, mentions)
  const r = await api.send(id, content, noteIds?.length ? { ...ctx, note_ids: noteIds } : ctx, attachments, topicId)
  return r.topic_id
}

/** A system notification for a notice or a question (design §2.7); plain replies only count as unread. */
function maybeNotify(ev: HubEvent) {
  const project = chat.state.threads.find((t) => t.id === ev.thread_id)?.project_id
    ?? wb.state.data?.tasks.find((t) => t.id === ev.task_id)?.project_id
  if (conversationMuted(project === 'misc' ? '' : project)) return
  if (ev.type === 'approval.requested' && ev.payload?.review !== 'ai') {
    notify('ask', 'Sous 需要你审批', ev.payload?.title ?? '', ev.id)
    return
  }
  if (ev.type !== 'message.assistant') return
  const kind = ev.payload?.kind
  if (kind !== 'notice' && kind !== 'ask') return
  const body = firstText(ev.payload.content ?? '') || (kind === 'ask' ? '有件事需要你决定' : '有新消息')
  notify(kind, kind === 'ask' ? 'Sous 想问你' : 'Sous', body, ev.id, () => {
    if (ev.thread_id) void followHash(`#thread=${encodeURIComponent(ev.thread_id)}`).catch(() => {})
  })
}
/** Answers an ask card: a user message with that text, pointing at the question. */
export async function replyToAsk(threadId: string, text: string, askId: string) {
  const t = chat.state.threads.find((x) => x.id === threadId)
  const context = t?.project_id ? { project_id: t.project_id } : currentContext()
  await api.send(threadId, text, { ...context, reply_to: askId })
}
const SEEN_KEY = 'sous.chatSeen'
function readSeen(): Record<string, number> {
  try {
    return JSON.parse(localStorage.getItem(SEEN_KEY) ?? '{}') as Record<string, number>
  } catch {
    return {}
  }
}
/** The newest message seq the user has seen, by thread (the unread badge). */
export const seen = new Store<{ bySeq: Record<string, number> }>({ bySeq: readSeen() })
export const useSeen = () => seen.use()
/** Marks a thread read up to seq. */
export function markSeen(threadId: string, seq: number) {
  if (!threadId || (seen.state.bySeq[threadId] ?? 0) >= seq) return
  seen.state.bySeq[threadId] = seq
  try {
    localStorage.setItem(SEEN_KEY, JSON.stringify(seen.state.bySeq))
  } catch {
    /* kept for this page only */
  }
  seen.emit()
}
/** Follows the URL hash: workbench routes and links from push notifications. */
export async function followHash(hash: string) {
  ui.state.runSheet = ''
  ui.state.newTask = ''
  ui.emit()
  const r = parseRoute(hash)
  if (botSession.state.enabled && (r.topic || r.thread)) {
    go(home)
    return
  }
  if (r.view === 'conversation' && !botSession.state.enabled) { go(home); return }
  if (r.topic) {
    await openTopic(r.topic)
    ui.state.chatOpen = true
    ui.state.tab = 'chat'
    ui.emit()
    history.replaceState(null, '', routeHash(ui.state.route))
    return
  }
  if (r.thread) {
    await openThread(r.thread)
    const thread = chat.state.threads.find((t) => t.id === r.thread)
    if (thread && !thread.project_id) ui.state.route = { view: 'supervisor', id: '' }
    ui.emit()
    history.replaceState(null, '', routeHash(ui.state.route))
    return
  }
  const wasSheet = ui.state.route.view === 'task' || ui.state.route.view === 'project'
  ui.state.route = { view: r.view, id: r.id }
  ui.state.tab = 'work'
  ui.emit()
  if (wasSheet && r.view !== 'task' && r.view !== 'project') restoreSheetFocus()
  // Old push links (#approvals, #task=) become workbench routes.
  if (!hash.startsWith('#/') && hash !== '') history.replaceState(null, '', routeHash(ui.state.route))
}
