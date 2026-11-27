import { Fragment, useEffect, useId, useLayoutEffect, useRef, useState, type ClipboardEvent, type DragEvent, type KeyboardEvent as ReactKeyboardEvent, type MouseEvent as ReactMouseEvent, type ReactNode } from 'react'
import { api, ApiError, request } from '../lib/api'
import type { Bot, BotAgent, BotDelivery } from '../lib/bot-api'
import { defaultDelivery, deliveryModes, runningRecipient, writableAgent } from '../lib/bot-work-view'
import { BotAvatar, HelperAvatar } from './BotParts'
import { DeliverySwitch } from './BotWorkParts'
import { openSupervisorSettings, ui as uiStore, useChat, useUi, useWb } from '../lib/app'
import { filesOf, formatSize, isImage, MAX_FILE, MAX_FILES, nameOf, readyIds, shrinkImage, uploading, type Pending } from '../lib/attachments'
import { useReducedMotion } from 'motion/react'
import { usePhone } from '../lib/phone'
import { scrollAfterResize } from '../lib/gesture'
import { activeProjects, filterProjects, insertMention, keptMentions, matchScore, mentionQuery, splitMentions, type MentionQuery } from '../lib/mention'
import { isAnswering, visibleMessages } from '../lib/reduce'
import { delivery, latestReport, reportedTasks, shownAt } from '../lib/chat-view'
import { isActive, useHelpers, useHelperSync } from '../lib/helper-tasks'
import { usePrefs } from '../lib/prefs'
import TaskCard from './TaskCard'
import type { RunView } from '../lib/runs'
import type { Attachment, Mention, Message, Project } from '../lib/types'
import { useDirectWorkspace } from '../lib/direct-workspace'
import Icon from './Icon'
import MessageView from './Message'
import RunChip from './RunChip'
import TopicList from './TopicList'
import { Popover, PopoverAnchor, PopoverContent, PopoverTrigger } from './ui/popover'

type Item = { kind: 'message'; seq: number; message: Message } | { kind: 'run'; seq: number; run: RunView } | { kind: 'task'; seq: number; id: string }
export interface TimelineEvent { id: string; at: number; seq: number; content: ReactNode }
type TimelineItem = Item | { kind: 'event'; event: TimelineEvent }

function insertTimelineEvents(items: Item[], events: TimelineEvent[]): TimelineItem[] {
  const sorted = [...events].sort((a, b) => a.at - b.at || a.seq - b.seq)
  const merged: TimelineItem[] = []
  let i = 0
  for (const item of items) {
    if (item.kind === 'message') {
      const { created_at: at, seq } = item.message
      while (i < sorted.length && (sorted[i].at < at || (sorted[i].at === at && sorted[i].seq <= seq))) {
        merged.push({ kind: 'event', event: sorted[i++] })
      }
    }
    merged.push(item)
  }
  return [...merged, ...sorted.slice(i).map((event) => ({ kind: 'event' as const, event }))]
}

const statusText = { connecting: '连接中', online: '在线', offline: '离线，正在重连' }

type ChatMode = 'topics' | 'timeline'
const MODE_KEY = 'sous.chatView'

function storedMode(): ChatMode {
  try {
    return localStorage.getItem(MODE_KEY) === 'topics' ? 'topics' : 'timeline'
  } catch {
    return 'timeline'
  }
}

export interface ChatContext {
  icon: string
  text: string
}

export interface RecipientRow {
  id: string
  name: string
  avatar?: Bot['avatar']
  helper?: string
  supervisor?: boolean
  hint?: string
  title?: string
  choose: () => void
}

export function RecipientList({ id, active, rows, setActive, choose, takeFocus }: {
  id: string; active: number; rows: RecipientRow[]; setActive: (index: number) => void; choose: (row: RecipientRow) => void; takeFocus: boolean
}) {
  return <div id={id} role="listbox" aria-label="收件人" tabIndex={takeFocus ? 0 : undefined} aria-activedescendant={takeFocus ? `${id}-${active}` : undefined}>
    {rows.map((row, i) => <button type="button" key={row.id} id={`${id}-${i}`} role="option" aria-selected={i === active}
      tabIndex={-1} className="bc-recipient-row" title={row.title} onMouseDown={(e) => e.preventDefault()}
      onMouseEnter={() => setActive(i)} onClick={() => choose(row)}>
      {row.helper === undefined ? <BotAvatar name={row.name} avatar={row.avatar} supervisor={row.supervisor} size="small-size" /> : <HelperAvatar name={row.helper} />}
      <span className="bc-recipient-name bc-ell">{row.name}</span>
      {row.hint && <small className="bc-fine bc-ell">{row.hint}</small>}
    </button>)}
  </div>
}

/**
 * One conversation with sous: a header with a chat picker, the timeline
 * (messages, Run chips, approvals) and the composer. The main chat column and
 * the project chats share it; they differ in which threads they list and how
 * a message is sent.
 */
export default function ChatView({ threadId, title, avatar, onSend, onSendIn, inbox = false, context, onDropContext, placeholder, empty, actions, leading, label, footerNotice, readOnlyFooter, disabled = false, focusSeq = 0, onConfigureSupervisor = openSupervisorSettings, bot }: {
  /** The shown thread; '' before a project chat's first message. */
  threadId: string
  footerNotice?: React.ReactNode
  readOnlyFooter?: ReactNode
  title: string
  avatar: ReactNode
  /** Sends from the main input; may return the topic the message started. */
  onSend?: (text: string, attachments: string[], mentions: Mention[], files?: Attachment[], deliveryMode?: BotDelivery) => Promise<unknown>
  /** Replies inside a topic; without it the chat has no topic view. */
  onSendIn?: (topicId: string, text: string) => Promise<unknown>
  /** The topic view starts with what needs the user. */
  inbox?: boolean
  context?: ChatContext | null
  onDropContext?: () => void
  placeholder: string
  empty: ReactNode
  actions?: ReactNode
  /** Drawn before the chat picker, e.g. a phone back button. */
  leading?: ReactNode
  label: string
  /** A closed meeting keeps the timeline but takes no more messages. */
  disabled?: boolean
  /** Scrolls to this message number and flashes it (a minutes reference). */
  focusSeq?: number
  /** A project dialog on a phone must close before opening the settings tab. */
  onConfigureSupervisor?: () => void
  bot?: {
    header: ReactNode
    recipient: ReactNode
    mention: ReactNode
    messages: Message[]
    timelineEvents?: TimelineEvent[]
    threadIds: string[]
    locate?: { id: string; nonce: number; highlightEvent?: boolean }
    content: (item: Item, previous?: Item) => ReactNode
    extra?: ReactNode
    earlier?: ReactNode
    unread?: number
    unloadedLatest?: boolean
    loadLatest?: () => Promise<void>
    onLatestVisibility?: (visible: boolean) => void
    focusInput?: number
    /** Bot API pages already specify display order, including read-only parts. */
    authoritative?: boolean
    answering?: boolean
    recipients?: {
      open: boolean
      setOpen: (open: boolean) => void
      ambiguous: boolean
      rows: RecipientRow[]
      mentions: (Omit<RecipientRow, 'choose'> & { projectId?: string; projectName?: string; choose?: () => void })[]
    }
    agent?: Pick<BotAgent, 'id' | 'state' | 'phase' | 'delivery_modes'>
    projectMentions?: boolean
    onDraftChange?: () => void
    resendDraft?: { text: string; consume: () => void }
  }
}) {
  const chatState = useChat()
  const uiState = useUi()
  const wbState = useWb()
  const [draft, setDraft] = useState('')
  const consumedDraft = useRef<NonNullable<typeof bot>['resendDraft']>(undefined)
  const [sending, setSending] = useState(false)
  const [sendError, setSendError] = useState('')
  const [pending, setPending] = useState<Pending[]>([])
  const [chosenDelivery, setChosenDelivery] = useState<BotDelivery>()
  const agent = bot?.agent
  const agentId = agent?.id
  const modes = deliveryModes(agent?.delivery_modes)
  const activeAgent = !!agent && runningRecipient(agent.state, agent.phase)
  const deliveryMode = activeAgent ? chosenDelivery && modes.includes(chosenDelivery) ? chosenDelivery : defaultDelivery(modes)
    : modes.includes('queue') ? 'queue' : undefined
  const attachmentsLocked = !!agent
  const attachmentHint = '子 agent 暂不支持附件'
  useEffect(() => { setChosenDelivery(undefined) }, [agentId, activeAgent])
  const [dragging, setDragging] = useState(false)
  const [typing, setTyping] = useState(false)
  const prevHeight = useRef<number | null>(null)
  const fileInput = useRef<HTMLInputElement>(null)
  const scroller = useRef<HTMLDivElement>(null)
  const messageList = useRef<HTMLDivElement>(null)
  const latestRow = useRef<HTMLDivElement>(null)
  const input = useRef<HTMLTextAreaElement>(null)
  const stick = useRef(true)
  const [returning, setReturning] = useState(false)
  const [latestVisible, setLatestVisible] = useState(false)
  const [bottomRequest, setBottomRequest] = useState(0)
  const phone = usePhone()
  const section = useRef<HTMLElement>(null)
  const composer = useRef<HTMLFormElement>(null)
  const composerBox = useRef<HTMLDivElement>(null)
  const supervisor = useDirectWorkspace()?.supervisor
  const acpPreview = supervisor?.module === 'acp'
  const acpSelected = acpPreview || supervisor?.selection === 'acp'
  const unbound = supervisor?.state === 'unbound'
  const missingModel = supervisor?.state === 'unconfigured'
  const [stopping, setStopping] = useState(false)
  const [stopError, setStopError] = useState('')
  // @ references: the projects picked so far, the query at the caret and the highlighted candidate.
  const [picked, setPicked] = useState<Mention[]>([])
  const [mq, setMq] = useState<MentionQuery | null>(null)
  const [active, setActive] = useState(0)
  const [dismissed, setDismissed] = useState(-1)
  const nextCaret = useRef<number | null>(null)
  const layer = useRef<HTMLDivElement>(null)
  const listId = useId()
  const [mode, setModeState] = useState<ChatMode>(storedMode)
  const [seqFocus, setSeqFocus] = useState(0)
  const topics = !!onSendIn && mode === 'topics'
  function setMode(m: ChatMode) {
    stick.current = true // the timeline opens at its end
    setModeState(m)
    try {
      localStorage.setItem(MODE_KEY, m)
    } catch {
      /* a convenience only */
    }
  }

  // Phone: the composer floats over the timeline, which scrolls under it; keep its height as padding.
  useEffect(() => {
    const el = composer.current
    if (bot || !phone || !el || typeof ResizeObserver === 'undefined') return
    const ro = new ResizeObserver(() => {
      section.current?.style.setProperty('--composer-h', `${el.offsetHeight}px`)
      if (stick.current && scroller.current) scroller.current.scrollTo({ top: scroller.current.scrollHeight })
    })
    ro.observe(el)
    return () => ro.disconnect()
  }, [phone, !!bot])

  useEffect(() => {
    const el = scroller.current
    if (!phone || !el || typeof ResizeObserver === 'undefined') return
    prevHeight.current = null
    const ro = new ResizeObserver(() => {
      const height = el.clientHeight
      if (prevHeight.current !== null && prevHeight.current !== height) {
        el.scrollTop = scrollAfterResize({ prevHeight: prevHeight.current, height, scrollTop: el.scrollTop, scrollHeight: el.scrollHeight, stick: stick.current })
      }
      prevHeight.current = height
    })
    ro.observe(el)
    return () => ro.disconnect()
  }, [phone])

  const nodeName = (id: string) => wbState.data?.nodes.find((n) => n.id === id)?.name ?? '机器'
  const reducedMotion = useReducedMotion()
  const messages = bot?.messages ?? chatState.messages[threadId] ?? []
  const answering = bot?.authoritative ? !!bot.answering : !unbound && !missingModel && threadId !== '' && isAnswering(chatState, threadId)

  const activeTopic = chatState.answering[threadId] ?? ''
  const activeReplyTo = messages.reduce((seq, m) =>
    m.role === 'user' && m.seen && (m.topic_id ?? '') === activeTopic ? Math.max(seq, m.seq) : seq, 0)
  useEffect(() => { setStopError('') }, [threadId, answering])

  async function stopTurn() {
    setStopping(true)
    setStopError('')
    try {
      await request('POST', `/api/v1/threads/${encodeURIComponent(threadId)}/supervisor/cancel`, { reply_to: activeReplyTo })
    } catch {
      setStopError('未能停止回合。它可能已结束或尚未开始，请检查最新回复。')
    } finally {
      setStopping(false)
    }
  }

  const { verbosity } = usePrefs()
  const helpers = useHelpers()
  const reported = bot?.authoritative ? new Map<string, number>() : reportedTasks(messages)
  useHelperSync([...reported.keys()], chatState.tasksRev + reported.size + messages.length, !bot?.authoritative)
  const shown = bot?.authoritative ? messages : visibleMessages(messages)
  const timeline: Item[] = shown.filter((m) => bot ? (m.kind !== 'silent' && m.kind !== 'step') : shownAt(m, verbosity)).filter((m) => bot?.authoritative || !bot || m.kind !== 'report' || !m.task_id).map((m) => ({ kind: 'message', seq: m.seq, message: m }))
  if (!bot?.authoritative && (bot || verbosity !== 'brief')) {
    for (const r of Object.values(chatState.runs)) {
      if (r.run.thread_id && (bot ? bot.threadIds.includes(r.run.thread_id) : r.run.thread_id === threadId)) timeline.push({ kind: 'run', seq: r.seq || r.run.created_at, run: r })
    }
  }
  // One card per helper task: where its first report is, or by when it started.
  for (const [id, seq] of reported) timeline.push({ kind: 'task', seq, id })
  for (const t of Object.values(helpers.tasks)) {
    if (bot?.authoritative || !(bot ? bot.threadIds.includes(t.thread_id) : threadId && t.thread_id === threadId) || reported.has(t.id)) continue
    const at = t.created_at < 1e12 ? t.created_at * 1000 : t.created_at
    const next = shown.find((m) => m.created_at >= at)
    timeline.push({ kind: 'task', seq: next ? next.seq - 0.25 : (shown.at(-1)?.seq ?? 0) + 0.25, id: t.id })
  }
  if (!bot?.authoritative) timeline.sort((a, b) => a.seq - b.seq)
  const visibleTimeline = bot?.timelineEvents?.length ? insertTimelineEvents(timeline, bot.timelineEvents) : timeline
  const previousItem = (index: number) => {
    const item = visibleTimeline[index - 1]
    return item?.kind === 'event' ? undefined : item
  }
  const projectOfThread = chatState.threads.find((t) => t.id === threadId)?.project_id
  const busyCount = Object.values(helpers.tasks).filter((t) => isActive(t.state) && (!projectOfThread || t.project_id === projectOfThread)).length
  const last = messages[messages.length - 1]
  const lastLength =
    (last ? last.content.length + (last.thinking?.length ?? 0) : 0) +
    Object.values(chatState.runs).reduce((n, r) => n + r.approvals.length + r.run.status.length, 0)

  const locate = bot?.locate
  const flashedBot = useRef<number | undefined>(undefined)
  const latestLoaded = !bot?.unloadedLatest
  const latestInView = () => {
    const el = scroller.current
    const row = latestRow.current
    if (!el?.clientHeight || !row) return false
    const end = row.getBoundingClientRect().bottom
    const top = el.getBoundingClientRect().top
    return end >= top && end <= top + el.clientHeight + 1
  }
  const measureLatest = () => setLatestVisible(latestInView())

  useLayoutEffect(() => {
    // Don't follow the tail while an explicit jump is waiting on an anchored page.
    if (topics || (locate && flashedBot.current !== locate.nonce)) return
    if (stick.current && scroller.current) scroller.current.scrollTo({ top: scroller.current.scrollHeight })
  }, [topics, threadId, messages.length, lastLength, uiState.tab, uiState.chatOpen, answering, visibleTimeline.length, locate])

  useLayoutEffect(measureLatest)
  useEffect(() => {
    const el = scroller.current
    const list = messageList.current
    if (!bot || !el || !list || typeof ResizeObserver === 'undefined') return
    const observer = new ResizeObserver(measureLatest)
    observer.observe(el); observer.observe(list)
    return () => observer.disconnect()
  }, [!!bot, topics])

  useEffect(() => {
    bot?.onLatestVisibility?.(latestLoaded && latestInView())
  }, [latestLoaded, latestVisible, bot?.onLatestVisibility])

  useLayoutEffect(() => {
    const el = scroller.current
    if (!bottomRequest || !el) return
    el.scrollTo({ top: el.scrollHeight, behavior: reducedMotion ? 'instant' : 'smooth' })
    measureLatest()
  }, [bottomRequest])

  async function returnToLatest() {
    if (returning) return
    setReturning(true)
    stick.current = false
    try {
      await bot?.loadLatest?.()
      setBottomRequest((n) => n + 1)
    } catch { /* The conversation supplies the error notice. */ }
    finally { setReturning(false) }
  }

  useEffect(() => {
    if (!bot?.focusInput) return
    input.current?.focus()
  }, [bot?.focusInput])

  const clearHighlight = useRef<() => void>(() => {})
  useEffect(() => () => clearHighlight.current(), [])
  useEffect(() => {
    if (!locate) { clearHighlight.current(); return }
    const scroll = scroller.current
    if (flashedBot.current === locate.nonce || !scroll) return
    clearHighlight.current()
    const jump = () => {
      const el = Array.from(scroll.querySelectorAll<HTMLElement>('[data-locate]')).find((n) => n.dataset.locate === locate.id)
      if (!el) return
      flashedBot.current = locate.nonce
      stick.current = false
      el.focus({ preventScroll: true })
      const row = el.getBoundingClientRect()
      const top = scroll.scrollTop + row.top - scroll.getBoundingClientRect().top + (row.height - scroll.clientHeight) / 2
      scroll.scrollTo({ top, behavior: reducedMotion ? 'instant' : 'smooth' })
      if (el.classList.contains('bc-location-event') && !locate.highlightEvent) return
      el.classList.add('bc-located')
      const timer = setTimeout(() => el.classList.remove('bc-located'), 1200)
      clearHighlight.current = () => { clearTimeout(timer); el.classList.remove('bc-located') }
    }
    // The phone push translates the whole pane. Wait for it without scrolling any ancestor of the timeline.
    const pane = scroll.closest('.bc-main[data-page]')
    const style = pane && !reducedMotion ? getComputedStyle(pane) : null
    if (!pane || style?.animationName !== 'bc-push-in' || style.transform === 'none') { jump(); return }
    const cleanup = () => {
      pane.removeEventListener('animationend', settled)
      pane.removeEventListener('animationcancel', settled)
    }
    const settled = (e: Event) => {
      if (e.target !== pane || (e as AnimationEvent).animationName !== 'bc-push-in') return
      cleanup()
      jump()
    }
    pane.addEventListener('animationend', settled)
    pane.addEventListener('animationcancel', settled)
    return cleanup
  }, [locate, visibleTimeline.length, bot?.extra, reducedMotion])

  // A minutes reference ([#12], linked as #seq-12): bring the cited message into view and flash it.
  const flashed = useRef(0)
  const wantedSeq = focusSeq || seqFocus
  useEffect(() => {
    if (!wantedSeq || !scroller.current || flashed.current === wantedSeq) return
    const el = scroller.current.querySelector<HTMLElement>(`[data-seq="${wantedSeq}"]`)
    if (!el) return
    flashed.current = wantedSeq
    stick.current = false
    el.scrollIntoView({ block: 'center' })
    el.setAttribute('data-flash', '')
    const timer = setTimeout(() => el.removeAttribute('data-flash'), 1300)
    return () => clearTimeout(timer)
  }, [wantedSeq, messages.length])

  function onTimelineClick(e: ReactMouseEvent<HTMLDivElement>) {
    const href = (e.target as HTMLElement).closest('a')?.getAttribute('href') ?? ''
    if (!href.startsWith('#seq-')) return
    e.preventDefault()
    setSeqFocus(0)
    requestAnimationFrame(() => setSeqFocus(Number(href.slice(5))))
  }

  useEffect(() => {
    const resend = bot?.resendDraft
    if (!resend || disabled || consumedDraft.current === resend) return
    consumedDraft.current = resend
    setDraft(text => text ? `${text}\n\n${resend.text}` : resend.text)
    input.current?.focus()
    resend.consume()
  }, [bot?.resendDraft, disabled])

  useLayoutEffect(() => {
    resize()
    const el = input.current
    if (el && nextCaret.current !== null) {
      el.focus()
      el.setSelectionRange(nextCaret.current, nextCaret.current)
      nextCaret.current = null
      syncLayer()
    }
  }, [draft])

  function onScroll() {
    const el = scroller.current
    if (el) stick.current = latestLoaded && el.scrollHeight - el.scrollTop - el.clientHeight <= (bot ? 1 : 80)
    if (bot) measureLatest()
  }

  // Files are uploaded as soon as they are added; the message refers to them by id.
  function addFiles(files: File[]) {
    if (files.length === 0) return
    if (attachmentsLocked) { setSendError(attachmentHint); return }
    if (acpPreview) { setSendError('当前模式暂不读取附件，请发送文字。'); return }
    const room = MAX_FILES - pending.length
    if (files.length > room) setSendError(`一条消息最多 ${MAX_FILES} 个附件`)
    else setSendError('')
    for (const original of files.slice(0, Math.max(room, 0))) {
      const key = `${Date.now()}-${Math.random().toString(36).slice(2)}`
      const name = nameOf(original)
      if (original.size > MAX_FILE) {
        setPending((l) => [...l, { key, name, size: original.size, status: 'error', error: '超过 20 MB' }])
        continue
      }
      const preview = isImage(original.type) ? URL.createObjectURL(original) : undefined
      setPending((l) => [...l, { key, name, size: original.size, preview, status: 'uploading' }])
      void (async () => {
        try {
          const file = await shrinkImage(original)
          const attachment = await api.upload(file, file === original ? name : file.name)
          setPending((l) => l.map((p) => (p.key === key ? { ...p, status: 'ready', attachment, size: attachment.size } : p)))
        } catch (e) {
          setPending((l) => l.map((p) => (p.key === key ? { ...p, status: 'error', error: (e as Error).message } : p)))
        }
      })()
    }
  }

  function removeFile(key: string) {
    setPending((l) => {
      const gone = l.find((p) => p.key === key)
      if (gone?.preview) URL.revokeObjectURL(gone.preview)
      return l.filter((p) => p.key !== key)
    })
  }

  function onPaste(e: ClipboardEvent<HTMLTextAreaElement>) {
    const files = filesOf(e.clipboardData, { paste: true })
    if (files.length === 0) return
    e.preventDefault()
    addFiles(files)
  }

  function onDrop(e: DragEvent) {
    setDragging(false)
    const files = filesOf(e.dataTransfer)
    if (files.length === 0) return
    e.preventDefault()
    addFiles(files)
  }

  const hasFiles = (e: DragEvent) => Array.from(e.dataTransfer?.types ?? []).includes('Files')
  const mentions = keptMentions(draft, picked)
  const projects = activeProjects(wbState.data?.projects)
  const recipients = bot?.recipients
  const pickingRecipient = !!recipients?.open
  const mentionOpen = !pickingRecipient && mq !== null && mq.start !== dismissed
  const candidates = mentionOpen && !recipients ? filterProjects(projects, mq.query) : []
  const popoverRef = useRef<HTMLDivElement>(null)
  const focusAfterRecipient = useRef(false)
  const recipientRows = pickingRecipient ? recipients.rows : mentionOpen && recipients ? recipients.mentions
    .map((row) => ({ row, score: Math.max(matchScore(row.name, mq.query), matchScore(row.projectName ?? row.name, mq.query)) }))
    .filter(({ score }) => score >= 0).sort((a, b) => b.score - a.score).slice(0, 8)
    .map(({ row }) => ({ ...row, choose: () => {
      if (row.projectId) chooseMention(row.projectId, row.name)
      else if (row.choose) {
        const caret = input.current?.selectionStart ?? mq.start
        nextCaret.current = mq.start
        setDraft((text) => text.slice(0, mq.start) + text.slice(caret))
        setMq(null)
        row.choose()
      }
    } })) : []
  const optionCount = recipients ? recipientRows.length : candidates.length
  const highlighted = Math.min(active, Math.max(optionCount - 1, 0))
  const focusRecipientList = () => popoverRef.current?.querySelector<HTMLElement>('[role=listbox]')?.focus()
  useEffect(() => {
    if (pickingRecipient) { setActive(0); focusRecipientList() }
  }, [pickingRecipient])

  function chooseRecipient(row: RecipientRow) {
    if (pickingRecipient) { focusAfterRecipient.current = true; recipients?.setOpen(false) }
    row.choose()
  }

  function moveOption(key: string) {
    const step = key === 'ArrowDown' ? 1 : -1
    const index = (highlighted + step + optionCount) % optionCount
    setActive(index)
    document.getElementById(`${listId}-${index}`)?.scrollIntoView?.({ block: 'nearest' })
  }

  // Looks for an @query at the caret after every edit or caret move.
  function syncMention() {
    const el = input.current
    if (!el) return
    const q = bot?.projectMentions !== false && el.selectionStart === el.selectionEnd ? mentionQuery(el.value, el.selectionStart) : null
    if (q?.start !== mq?.start || q?.query !== mq?.query) setActive(0)
    if (!q) setDismissed(-1)
    setMq(q)
  }

  function chooseMention(projectId: string, name: string) {
    const el = input.current
    if (!el || !mq) return
    const r = insertMention(el.value, mq, el.selectionStart, name)
    nextCaret.current = r.caret
    setDraft(r.text)
    setPicked((l) => [...l.filter((m) => m.project_id !== projectId && (!recipients || m.name !== name)), { project_id: projectId, name }])
    setMq(null)
  }

  function syncLayer() {
    if (layer.current && input.current) layer.current.scrollTop = input.current.scrollTop
  }

  const ids = readyIds(pending)
  const removeAttachments = attachmentsLocked && pending.length > 0
  const canSend = !disabled && !!onSend && (!agent || writableAgent(agent)) && !removeAttachments && !recipients?.ambiguous && (draft.trim() !== '' || ids.length > 0) && !uploading(pending) && !sending

  const showStop = !bot?.authoritative && acpPreview && answering && activeReplyTo > 0
  const stopLabel = stopping ? '正在停止…' : '停止本轮'
  const actionClass = bot ? 'bc-icon-btn bc-send bc-primary' : 'w-8 h-8 rounded-full border-0 flex-none bg-ink text-page grid place-items-center transition-transform active:scale-95 disabled:bg-sunken disabled:text-faint disabled:opacity-100 max-[760px]:w-9 max-[760px]:h-9 max-[760px]:bg-accent max-[760px]:text-accent-text'

  async function submit() {
    if (!canSend) return
    const text = bot?.authoritative ? draft : draft.trim()
    stick.current = true
    setSending(true)
    setSendError('')
    let needsRecipient = false
    try {
      if (!onSend) return
      const topic = await (bot?.authoritative ? onSend(text, ids, mentions, pending.flatMap((p) => p.attachment ? [p.attachment] : []), deliveryMode) : onSend(text, ids, mentions))
      if (typeof topic === 'string' && topic && topics) {
        // Bring the topic the message started into view, folded: opening it is the user's click.
        uiStore.state.revealTopic = topic
        uiStore.emit()
      }
      setDraft('')
      setChosenDelivery(undefined)
      setPicked([])
      setMq(null)
      for (const p of pending) if (p.preview) URL.revokeObjectURL(p.preview)
      setPending([])
      stick.current = true
    } catch (e) {
      needsRecipient = !!recipients && e instanceof ApiError && e.code === 'ambiguous_mention'
      setSendError(needsRecipient ? '' : (e as Error).message)
    } finally {
      setSending(false)
      if (!needsRecipient) input.current?.focus()
    }
  }

  const [touch] = useState(() => typeof matchMedia !== 'undefined' && matchMedia('(pointer: coarse)').matches)
  function onKey(e: ReactKeyboardEvent<HTMLTextAreaElement>) {
    const composing = e.nativeEvent.isComposing || e.keyCode === 229
    if (mentionOpen && !composing) {
      if (e.key === 'Escape') {
        e.preventDefault()
        e.stopPropagation()
        setDismissed(mq.start)
        return
      }
      if (optionCount > 0) {
        if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
          e.preventDefault()
          moveOption(e.key)
          return
        }
        if ((e.key === 'Enter' || e.key === 'Tab') && !e.shiftKey) {
          e.preventDefault()
          if (recipients) chooseRecipient(recipientRows[highlighted])
          else chooseMention(candidates[highlighted].id, candidates[highlighted].name)
          return
        }
      }
    }
    if (!touch && e.key === 'Enter' && !e.shiftKey && !e.nativeEvent.isComposing && e.keyCode !== 229) {
      e.preventDefault()
      void submit()
    }
  }
  function resize() {
    if (!input.current) return
    input.current.style.height = bot ? '32px' : 'auto'
    input.current.style.height = Math.min(Math.max(bot ? 32 : 0, input.current.scrollHeight), 220) + 'px'
  }

  const dot = uiState.status === 'online' ? 'bg-ok' : uiState.status === 'offline' ? 'bg-danger' : 'bg-faint'

  const composeNotices = <>
    {(unbound || missingModel) && supervisor?.notice && <p className="text-muted text-[12.5px] m-0 ml-2">{supervisor.notice}</p>}
    {unbound && !acpSelected && <p className="text-muted text-[12.5px] m-0 ml-2" role="status">Sous 还没开始工作。消息会保存，暂时不会收到回复；</p>}
    {(missingModel || (unbound && acpSelected)) && <p className="text-muted text-[12.5px] m-0 ml-2" role="status">
      {missingModel ? '还没选模型。' : 'Sous 还没连上模型。'}消息会保存，暂时不会收到回复。
      {supervisor?.choices && <> <button type="button" className="link accent" onClick={onConfigureSupervisor}>选模型</button></>}
    </p>}
    {footerNotice}
    {stopError && <p role="alert" className="text-danger text-[12.5px] m-0 px-2">{stopError}</p>}
    {sendError && !recipients?.ambiguous && <p className="text-danger text-[12.5px] m-0 px-2 flex items-center gap-1" role="alert"><Icon name="alert" size={13} />{sendError}</p>}
  </>

  return (
    <section ref={section} className={`flex flex-col min-h-0 h-full min-w-0 ${bot ? 'bc-chat' : phone ? 'chat-phone' : ''}`} aria-label={label} data-typing={phone && typing ? '' : undefined}>
      {bot ? bot.header : <header className="chat-head flex items-center gap-1 pt-[calc(10px+var(--safe-t))] pr-2.5 pb-2 pl-3 border-b border-line">
        <div className="flex items-center gap-2 min-w-0">
        {leading}
          <div className="flex items-center gap-2 min-w-0 pl-1 pr-2 h-9">
            <span className="relative grid place-items-center flex-none">
              {avatar}
              <span className={`absolute -bottom-0.5 -right-0.5 w-2.5 h-2.5 rounded-full shadow-[0_0_0_2px_var(--chrome)] ${dot}`} title={statusText[uiState.status]}></span>
            </span>
            <span className="overflow-hidden text-ellipsis whitespace-nowrap text-[14px] font-semibold">{title}</span>
          </div>
        </div>
        <span className="flex-1"></span>
        <div className={phone ? 'glass-group glass gap-0.5 px-1.5 min-w-0' : 'contents'}>
          {onSendIn && (
            <button className="icon-btn" aria-label={topics ? '按时间查看' : '按话题查看'} data-tip={topics ? '按时间查看' : '按话题查看'} data-tip-pos="bottom"
              aria-pressed={!topics} onClick={() => setMode(topics ? 'timeline' : 'topics')}>
              <Icon name={topics ? 'list' : 'layers'} size={17} />
            </button>
          )}
          {actions}
        </div>
      </header>}

      <div className={bot ? 'bc-timeline-frame' : 'contents'}>
      <div className={bot ? "bc-timeline bc-scroll" : "chat-scroll flex-1 min-w-0 overflow-y-auto overflow-x-hidden overscroll-contain"} ref={scroller} onScroll={onScroll} onClick={onTimelineClick}>
        {topics && onSendIn ? (
          // .topic-col: with a topic open (TopicList's data-filled) app.css makes the column a flex box the
          // card fills, so only the card's messages scroll; all folded, the list flows and scrolls here.
          <div className="topic-col mx-auto max-w-[820px] px-3 pt-3 pb-4 grid grid-cols-[minmax(0,1fr)]">
            <TopicList threadId={threadId} sendIn={onSendIn} empty={empty} inbox={inbox} />
          </div>
        ) : (
        <div ref={messageList} className={bot ? "bc-messages" : "mx-auto max-w-[820px] px-4 pt-4 pb-4 grid grid-cols-[minmax(0,1fr)] gap-5"}>
          {bot?.earlier}
          {visibleTimeline.length === 0 && !answering && <div className="grid justify-items-center gap-3 text-center pt-[14dvh] px-2 rise">{empty}</div>}
          {visibleTimeline.map((item, i) => item.kind === 'event' ? <Fragment key={`event-${item.event.id}`}>{item.event.content}</Fragment> : (
            <Fragment key={item.kind === 'message' ? item.message.id : item.kind === 'task' ? `task-${item.id}` : item.run.run.id}>
              {bot ? bot.content(item, previousItem(i)) : item.kind === 'message' ? (
              <div data-seq={item.message.seq} className="min-w-0">
                <MessageView message={item.message} delivery={item.message.role === 'user' && item.message.kind !== 'trigger' && !disabled ? delivery(item.message, messages) : undefined} />
              </div>
            ) : item.kind === 'task' ? (
              <TaskCard id={item.id} report={latestReport(messages, item.id)} />
            ) : (
              <RunChip view={item.run} nodeName={nodeName} />
            )}
            </Fragment>
          ))}
          {bot && visibleTimeline.length > 0 && <div ref={latestRow} className="bc-timeline-end" aria-hidden="true" />}
          {bot?.extra}
          {answering && !messages.some((m) => m.streaming) && (
            <div className="flex items-center gap-2 text-[13px] text-muted h-6" aria-label="正在思考">
              <span className="flex gap-1">
                <span className="typing-dot w-1.5 h-1.5 rounded-full bg-muted"></span>
                <span className="typing-dot w-1.5 h-1.5 rounded-full bg-muted"></span>
                <span className="typing-dot w-1.5 h-1.5 rounded-full bg-muted"></span>
              </span>
              正在思考
            </div>
          )}
          {!bot && busyCount > 0 && (
            <p className="m-0 flex items-center gap-1.5 text-[12.5px] text-muted" role="status" data-testid="busy-hint">
              <span className="w-1.5 h-1.5 rounded-full bg-accent live-dot"></span>Sous 正在处理 {busyCount} 件事
            </p>
          )}
        </div>
        )}
      </div>
      {bot && (!latestLoaded || (visibleTimeline.length > 0 && !latestVisible)) && <button type="button" className="bc-back-latest bc-inline bc-aux"
        disabled={returning} onClick={() => void returnToLatest()}><Icon name="down" size={14} />{bot.unread ? `${bot.unread} 条新消息` : '回到最新'}</button>}
      </div>

      {!disabled && <form ref={composer} className={bot ? "bc-compose" : "chat-composer px-3 pt-1 pb-[calc(12px+var(--safe-b))] grid gap-1.5 mx-auto w-full max-w-[852px]"} onSubmit={(e) => { e.preventDefault(); void submit() }}>
        {!bot && phone && typing && <button type="button" className="kb-hide glass-btn glass" aria-label="收起键盘"
          onPointerDown={(e) => e.preventDefault()} onClick={() => input.current?.blur()}><Icon name="chevron" size={18} /></button>}
        {!bot && composeNotices}
        <Popover open={pickingRecipient || mentionOpen} onOpenChange={(o) => {
          if (!o && mq) setDismissed(mq.start)
          recipients?.setOpen(o)
        }}>
        <PopoverAnchor asChild>
        <div
          ref={composerBox}
          className={bot ? 'bc-composer' : phone
            ? 'composer-box glass relative grid gap-1 rounded-[26px] px-3.5 pt-2 pb-2 cursor-text'
            : `relative grid grid-cols-[minmax(0,1fr)_auto] gap-1 bg-panel rounded-[16px] border border-line-strong px-3 pt-2.5 pb-2 shadow-[var(--shadow-sm)] focus-within:border-[color-mix(in_srgb,var(--text)_28%,transparent)] transition-colors cursor-text`}
          onClick={(e) => { if (!(e.target as HTMLElement).closest('button')) input.current?.focus() }}
          onPointerDown={(e) => {
            // Keep taps on composer controls from moving with the tab bar on input blur.
            if (phone && document.activeElement === input.current && (e.target as Element).closest('button')) e.preventDefault()
          }}
          onDragOver={(e) => { if (!acpPreview && hasFiles(e)) { e.preventDefault(); if (!attachmentsLocked) setDragging(true) } }}
          onDragLeave={(e) => { if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setDragging(false) }}
          onDrop={onDrop}
        >
          {bot && <div className="bc-compose-top">{bot.recipient}</div>}
          {dragging && (
            <div className="absolute inset-0 z-10 grid place-items-center rounded-[inherit] border-2 border-dashed border-accent bg-[color-mix(in_srgb,var(--accent)_8%,var(--panel))] text-[13px] text-accent pointer-events-none">
              松开以添加图片或文件
            </div>
          )}
          {removeAttachments && <p className="bc-attachment-note bc-fine" role="status">{attachmentHint}，请在发送前移除附件。</p>}
          {pending.length > 0 && (
            <ul className="composer-tray col-span-2 m-0 p-0 list-none flex gap-2 flex-wrap pt-0.5" aria-label="附件">
              {pending.map((p) => (
                <li key={p.key} className="relative group/att" title={p.error ? `${p.name}：${p.error}` : `${p.name}（${formatSize(p.size)}）`}>
                  {p.preview ? (
                    <img src={p.preview} alt={p.name} className={`block w-14 h-14 rounded-[10px] object-cover bg-sunken ${p.status === 'error' ? 'opacity-40' : ''}`} />
                  ) : (
                    <span className={`flex items-center gap-1.5 h-14 max-w-[190px] px-2.5 rounded-[10px] bg-sunken text-[12px] ${p.status === 'error' ? 'text-danger' : 'text-muted'}`}>
                      <Icon name="file" size={16} className="flex-none" />
                      <span className="grid min-w-0">
                        <span className="overflow-hidden text-ellipsis whitespace-nowrap text-ink">{p.name}</span>
                        <span className="text-faint">{p.error ?? formatSize(p.size)}</span>
                      </span>
                    </span>
                  )}
                  {p.status === 'uploading' && (
                    <span className="absolute inset-0 grid place-items-center rounded-[10px] bg-[color-mix(in_srgb,var(--panel)_55%,transparent)]" aria-label="正在上传">
                      <Icon name="refresh" size={16} className="spin text-muted" />
                    </span>
                  )}
                  {p.status === 'error' && p.preview && (
                    <span className="absolute inset-0 grid place-items-center text-danger" aria-label={p.error}><Icon name="alert" size={16} /></span>
                  )}
                  <button
                    type="button"
                    aria-label={`移除 ${p.name}`}
                    className="absolute -top-1.5 -right-1.5 w-[18px] h-[18px] rounded-full border-0 grid place-items-center bg-ink text-page shadow-soft"
                    onClick={() => removeFile(p.key)}
                  >
                    <Icon name="x" size={10} stroke={3} />
                  </button>
                </li>
              ))}
            </ul>
          )}
          {recipients && (pickingRecipient || mentionOpen) && <PopoverContent ref={popoverRef} side="top" sideOffset={8}
            className="bc-recipient-popup" role={pickingRecipient ? 'dialog' : 'presentation'}
            aria-label={recipients.ambiguous ? '有同名的，选一个' : '收件人'}
            onOpenAutoFocus={(e) => { e.preventDefault(); if (pickingRecipient) focusRecipientList() }}
            onCloseAutoFocus={(e) => {
              e.preventDefault()
              if (focusAfterRecipient.current) { focusAfterRecipient.current = false; input.current?.focus() }
            }}
            onEscapeKeyDown={() => { if (pickingRecipient) focusAfterRecipient.current = true }}
            onInteractOutside={(e) => {
              const target = e.target as HTMLElement
              if (composerBox.current?.contains(target) && (mentionOpen || target.closest('[data-recipient-trigger]'))) e.preventDefault()
            }}
            onKeyDown={(e) => {
              if (!pickingRecipient || !optionCount || e.nativeEvent.isComposing) return
              if (e.key === 'ArrowDown' || e.key === 'ArrowUp') { e.preventDefault(); moveOption(e.key) }
              if (e.key === 'Enter') { e.preventDefault(); chooseRecipient(recipientRows[highlighted]) }
            }}>
            {recipients.ambiguous && <p className="bc-recipient-note bc-fine">有同名的，选一个</p>}
            {optionCount > 0 ? <RecipientList id={listId} active={highlighted} rows={recipientRows} setActive={setActive} choose={chooseRecipient} takeFocus={pickingRecipient} />
              : <p className="bc-recipient-note bc-fine" role="status">没有匹配的收件人</p>}
          </PopoverContent>}
          {/* In the legacy @ list, focus stays in the text. */}
            {!recipients && mentionOpen && (
              <PopoverContent
                role="presentation"
                side="top"
                sideOffset={8}
                className="mention-menu w-[min(320px,var(--radix-popover-trigger-width))] max-h-[min(300px,40dvh,var(--radix-popover-content-available-height))] p-1 grid gap-0.5 content-start"
                onOpenAutoFocus={(e) => e.preventDefault()}
                onCloseAutoFocus={(e) => e.preventDefault()}
                // Clicks and focus in the composer (moving the caret) keep it open.
                onInteractOutside={(e) => { if (composerBox.current?.contains(e.target as Node)) e.preventDefault() }}
              >
                <p className="m-0 px-2 pt-1 pb-0.5 text-[11.5px] text-faint">引用项目</p>
                {candidates.length === 0 ? (
                  <p className="m-0 px-2 py-2 text-[12.5px] text-muted" role="status">
                    {projects.length === 0 ? '没有可引用的项目' : `没有匹配“${mq.query}”的项目`}
                  </p>
                ) : (
                  <div id={listId} role="listbox" aria-label="引用项目" className="grid gap-0.5">
                    {candidates.map((p, i) => (
                      <button
                        key={p.id}
                        id={`${listId}-${i}`}
                        type="button"
                        role="option"
                        tabIndex={-1}
                        aria-selected={i === highlighted}
                        className={`border-0 text-left px-2 h-8 rounded-[8px] flex items-center text-[13px] min-w-0 ${i === highlighted ? 'bg-hover text-ink' : 'bg-transparent text-ink'}`}
                        onMouseDown={(e) => e.preventDefault()}
                        onMouseEnter={() => setActive(i)}
                        onClick={() => chooseMention(p.id, p.name)}
                      >
                        <span className="overflow-hidden text-ellipsis whitespace-nowrap">{p.name}</span>
                      </button>
                    ))}
                  </div>
                )}
              </PopoverContent>
            )}
          <div className={bot ? "bc-compose-input relative min-w-0" : "composer-input relative col-span-2 min-w-0"}>
            {mentions.length > 0 && (
              <div ref={layer} className="mention-layer" aria-hidden="true">
                {splitMentions(draft, mentions).map((seg, i) => (seg.mention ? <mark key={i}>{seg.text}</mark> : <span key={i}>{seg.text}</span>))}
                {'\n'}
              </div>
            )}
            <textarea
              ref={input}
              value={draft}
              rows={1}
              placeholder={topics ? `${placeholder.replace(/…$/, '')}（开一个新话题）…` : placeholder}
              title={touch ? undefined : 'Enter 发送，Shift+Enter 换行，@ 引用项目'}
              onChange={(e) => { setDraft(e.target.value); syncMention(); bot?.onDraftChange?.(); if (sendError) setSendError('') }}
              onSelect={syncMention}
              onFocus={() => {
                setTyping(true)
                if (phone && stick.current) requestAnimationFrame(() => {
                  if (scroller.current) scroller.current.scrollTop = scroller.current.scrollHeight
                })
              }}
              onBlur={() => { setTyping(false); setMq(null) }}
              onScroll={syncLayer}
              onInput={resize}
              onKeyDown={onKey}
              onPaste={onPaste}
              disabled={disabled}
              aria-label={bot ? "发消息" : "消息"}
              aria-autocomplete="list"
              aria-expanded={mentionOpen && optionCount > 0}
              aria-controls={mentionOpen && optionCount > 0 ? listId : undefined}
              aria-activedescendant={mentionOpen && optionCount > 0 ? `${listId}-${highlighted}` : undefined}
              className={bot ? "relative bc-draft" : "relative w-full border-0 outline-0 resize-none bg-transparent px-0.5 py-0.5 min-h-[44px] max-h-[220px] max-[760px]:min-h-[36px] max-[760px]:max-h-[160px] leading-[1.55] text-[14px] !shadow-none placeholder:text-faint"}
            ></textarea>
          </div>
          <div className={bot ? "bc-tools-wrap" : "contents"}>
          <div className={bot ? "bc-compose-tools" : "composer-tools flex items-center gap-1 min-w-0"}>
            <input
              ref={fileInput}
              type="file"
              multiple
              hidden
              onChange={(e) => { addFiles(Array.from(e.currentTarget.files ?? [])); e.currentTarget.value = '' }}
            />
            {attachmentsLocked ? <span className="bc-attachment-locked bc-inline" data-tip={attachmentHint}>
              <button type="button" className="bc-icon-btn" aria-label="附件" disabled><Icon name="plus" size={16} /></button>
            </span> : !acpPreview && <button
              type="button"
              className={bot ? "bc-icon-btn" : "icon-btn flex-none"}
              aria-label={bot ? "附件" : "添加图片或文件"}
              data-tip="添加图片或文件（也可以直接粘贴、拖进来）"
              disabled={disabled}
              onClick={() => fileInput.current?.click()}
            >
              <Icon name={bot ? "plus" : "paperclip"} size={16} />
            </button>}
            {bot?.mention}
            {!bot && <span className="w-1 flex-none"></span>}
            {context ? (
              <span className="inline-flex gap-1 items-center text-[12px] text-muted bg-sunken rounded-[8px] h-7 pl-2 pr-0.5 max-w-full min-w-0" title="sous 会知道你在看这个">
                <Icon name={context.icon} size={13} className="flex-none" /><span className="overflow-hidden text-ellipsis whitespace-nowrap">{context.text}</span>
                {onDropContext && (
                  <button
                    type="button"
                    aria-label="不带上这个"
                    className="border-0 bg-transparent text-current p-1 grid rounded-[6px] hover:bg-hover hover:text-ink"
                    onClick={onDropContext}
                  >
                    <Icon name="x" size={12} stroke={2.4} />
                  </button>
                )}
              </span>
            ) : null}
            {!bot && <span className="flex-1"></span>}
          </div>
          <div className={bot ? "bc-compose-send" : "composer-send self-end flex items-center gap-1"}>
            {activeAgent && <DeliverySwitch available={modes} value={deliveryMode} onChange={setChosenDelivery} />}
            {showStop && <button type="button" className={actionClass} aria-label={stopLabel} data-tip={stopLabel}
              disabled={stopping} onClick={() => void stopTurn()}>
              <Icon name={stopping ? 'refresh' : 'stop'} size={16} className={stopping ? 'spin' : ''} />
            </button>}
            {(!showStop || canSend) && <button type="submit" className={actionClass} disabled={!canSend} aria-label="发送">
              <Icon name={sending ? 'refresh' : 'send'} size={16} stroke={2.2} className={sending ? 'spin' : ''} />
            </button>}
          </div>
          </div>
        </div>
        </PopoverAnchor>
        </Popover>
        {bot && composeNotices}
      </form>}
      {disabled && readOnlyFooter}
    </section>
  )
}
