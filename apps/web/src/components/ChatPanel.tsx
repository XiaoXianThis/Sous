import { confirmAction } from './ConfirmAction'
import { useCallback, useEffect, useRef, useState } from 'react'
import { api, ApiError } from '../lib/api'
import { chat, loadThread, markSeen, openSupervisorSettings, sendToProject, useChat, useUi, useWb, withMentions } from '../lib/app'
import { inThread, isSupervisor, useConversationSeen, type Conversation, type Todo } from '../lib/bot-chat'
import { botApi, type BotAgent, type BotCandidate, type BotDelivery, type BotMessage as RemoteMessage } from '../lib/bot-api'
import { defaultDelivery, deliveryModes, runningRecipient, writableAgent } from '../lib/bot-work-view'
import { TaskPhase, WorkWarning } from './BotWorkParts'
import { botResultTaskId, latestTaskReport, linkedTaskCards, pendingTaskTodos, projectTaskFollowUps, taskAnchors, taskFollowUp, taskOf, withoutShownHandoffNotes } from '../lib/bot-result'
import { botSession, isBotThinking, useBotSession } from '../lib/bot-session'
import { BotTimelineMessage, isBotTimelineRow, toTimelineMessage } from './BotTimelineMessage'
import { firstText, latestReport } from '../lib/chat-view'
import { useHelpers } from '../lib/helper-tasks'
import { mergeHistory } from '../lib/reduce'
import { conversationMuted, muteConversation } from '../lib/prefs'
import { setArchived } from '../lib/projects'
import { useDirectWorkspace } from '../lib/direct-workspace'
import { desktopPage } from '../lib/desktop-workspace'
import type { Plan } from '../lib/topics-plans'
import type { Attachment, Mention, Message } from '../lib/types'
import ApprovalCard from './ApprovalCard'
import AutoProjectStatus from './AutoProjectStatus'
import { helperLabel, type TeamTask } from '../lib/bot-scene'
import { Appear, BotAvatar, BotMessage, BotMessageRow, BotPlanCard, BotThreadHeading, EventLine, HelperAvatar, HelperStatus, IconButton, isLegacyBotRow, ResultFileCount, Ring } from './BotParts'
import ChatView, { type RecipientRow, type TimelineEvent } from './ChatView'
import { CollaborationEntry, CollaborationSummaries, collaborationSummaryAnchor } from './BotCollaboration'
import { collaborationPeerId, collaborationQuestionLevel, collaborationSummaryGroups, compareCollaborationPosition, isCurrentLead } from '../lib/bot-collaboration'
import Icon from './Icon'
import Markdown from './Markdown'
import MeetingView from './MeetingView'
import RunChip from './RunChip'
import { Popover, PopoverContent, PopoverTrigger } from './ui/popover'

interface Props {
  conversation: Conversation
  tasks: TeamTask[]
  onJump?: (conversation: string, message: string) => void
  onAccess?: (id: string) => void
  onCollaboration?: (id: string, owner: string, summaryId?: string) => void
  onResend?: (id: string, text: string) => void
  resendDraft?: { text: string; consume: () => void }
  limit?: number
  running?: number
  teamOpen: boolean
  onTeam: () => void
  onBack: () => void
  onProfile: () => void
  onTask: (id: string) => void
  onPlan: (id: string) => void
  onResult: (id: string) => void
  onApprove: (plan: Plan, via: 'plan_page' | 'main_chat') => Promise<void>
  onArchive: () => void
  onLocate: (id: string) => void
  plans: Plan[]
  todos: Todo[]
  locate?: { id: string; nonce: number; highlightEvent?: boolean }
  focusInput: number
  backLabel: string
}

const initialPage = 50

export default function ChatPanel(props: Props) {
  const { conversation: c, tasks, limit, running, teamOpen, onTeam, onBack, onProfile, onTask, onPlan, onResult, onApprove, onArchive, onLocate, onJump, onAccess, plans, todos, locate, focusInput, backLabel } = props
  const remote = c.remote
  const supervisor = isSupervisor(c)
  const canRoute = supervisor && remote?.kind === 'main'
  const bots = useBotSession()
  const supervisorMain = bots.conversations.find((row) => row.kind === 'main' && (bots.bots[row.bot_id]?.kind === 'supervisor' || row.bot_id === 'sup'))?.id
  const data = useWb().data
  const detail = remote && bots.details[remote.id]
  const readOnly = !!(remote?.read_only || remote?.archived || detail?.conversation.read_only || detail?.conversation.archived || c.bot?.archived_at)
  const state = useChat()
  const ui = useUi()
  const helpers = useHelpers()
  const workspace = useDirectWorkspace()
  const [query, setQuery] = useState('')
  const [searching, setSearching] = useState(false)
  const [loading, setLoading] = useState(false)
  const [exhausted, setExhausted] = useState<Record<string, boolean>>({})
  const [error, setError] = useState('')
  const [muted, setMuted] = useState(() => conversationMuted(c.id))
  const thread = c.threads[0]
  const threadId = thread?.id ?? ''
  const remoteId = remote?.id ?? ''
  const page = bots.messages[remoteId]
  const live = bots.live[remoteId]
  const openTodos = todos.flatMap(({ remote: todo }) => todo && todo.bot_id === remote?.bot_id ? [todo] : [])
  const todoByMessage = new Map(openTodos.flatMap((todo) => todo.message_id ? [[todo.message_id, todo] as const] : []))
  const stored = withoutShownHandoffNotes(page?.messages ?? [])
  const notes = new Map((page?.messages ?? []).map((m) => [m.id, m.body]))
  const resultsBot = remote && stored.some((m) => botResultTaskId(m, todoByMessage.get(m.id)) || (m.kind === 'delegate' && taskOf(m))) ? remote.bot_id : undefined
  const resultItems = resultsBot ? bots.teamsWithResults[resultsBot]?.items ?? [] : []
  const warnings = remote?.project_id ? bots.warnings[remote.bot_id] ?? [] : []
  const chains = linkedTaskCards(resultItems)
  const anchors = taskAnchors(stored, chains.root, todoByMessage)
  const taskTodos = pendingTaskTodos(openTodos)
  const partMarkers = new Map<number, string[]>()
  for (const part of page?.parts ?? []) {
    const seq = part.kind === 'compacted' ? part.covers_up_to : part.first_seq
    if (!seq) continue
    const label = part.kind === 'compacted' ? '已整理 · 更早的在搜索里' : part.kind === 'meeting' ? '历史会议 · 只读' : '历史消息 · 只读'
    partMarkers.set(seq, [...(partMarkers.get(seq) ?? []), label])
  }
  const firstLegacy = stored.find((m) => m.legacy)?.seq
  if (firstLegacy && !partMarkers.has(firstLegacy)) partMarkers.set(firstLegacy, ['历史消息 · 只读'])
  const separators = new Set(warnings.flatMap((warning) => warning.anchor_message_id ? [warning.anchor_message_id] : []))
  const followUps = projectTaskFollowUps(stored, anchors, chains, resultItems, taskTodos, todoByMessage, separators, partMarkers)
  const followUpAnchor = (m?: RemoteMessage) => taskFollowUp(m, anchors, chains.root, m && todoByMessage.get(m.id))
  const timelineItems = stored.filter((m) => !followUpAnchor(m) || followUps.rows.has(m.id) || separators.has(m.id) || partMarkers.has(m.seq)).map(toTimelineMessage)
  if (live && !page?.around) timelineItems.push({ id: live.id, thread_id: remoteId, role: 'assistant', seq: 0, created_at: live.at, content: live.text, streaming: true })
  const messages = remote ? timelineItems : inThread(state.messages, c.threads)
  const mayHaveEarlier = remote ? !!page?.next_before : c.threads.some((t) => !exhausted[t.id] && (state.messages[t.id]?.filter((m) => !m.streaming).length ?? 0) >= initialPage)
  const activePlans = todos.filter((t) => t.project === c.id)
  const [searchResults, setSearchResults] = useState<RemoteMessage[]>([])
  const [candidates, setCandidates] = useState<BotCandidate[]>([])
  const [recipient, setRecipient] = useState<BotCandidate>()
  const [agentTarget, setAgentTarget] = useState<{ id: string; name: string }>()
  const [recipientOpen, setRecipientOpen] = useState(false)
  const [resendToCurrent, setResendToCurrent] = useState(!!props.resendDraft)
  useEffect(() => { if (props.resendDraft) setResendToCurrent(true) }, [props.resendDraft])
  const agentThread = remote?.kind === 'agent'
  const threadAgent = agentThread ? detail?.agent ?? detail?.conversation.agent : undefined
  const agentOf = (task: TeamTask): BotAgent | undefined => task.agentId && task.conversationId ? {
    id: task.agentId, task_id: task.id, state: task.state, phase: task.phase, delivery_modes: task.deliveryModes,
  } : undefined
  const agentChoices = remote?.kind === 'main' && !supervisor ? tasks.flatMap((task) => {
    const agent = agentOf(task)
    return agent && writableAgent(agent) ? [{ task, agent }] : []
  }) : []
  const selectedAgent = threadAgent ?? (agentTarget && (agentChoices.find(({ agent }) => agent.id === agentTarget.id)?.agent ?? {
    id: agentTarget.id, state: '', task_id: '', delivery_modes: [],
  }))
  const retry = useRef(new Map<string, string>())
  const summaryTarget = !!locate?.id.startsWith(collaborationSummaryAnchor(''))
  const targetFound = !!locate && stored.some((m) => m.id === locate.id)
  const lastJump = useRef<number | undefined>(undefined)
  const tailVisible = useRef(false)
  const readSeq = stored.reduce((max, m) => !m.legacy && m.to.includes('user') ? Math.max(max, m.seq) : max, 0)
  const serverTail = remote?.last_message?.id
  const hasTail = !!page && (!page.around || (!!serverTail && stored.some((m) => m.id === serverTail)))
  const visible = !ui.settings && !ui.meeting && !ui.notesOpen
  const search = query.trim()

  useConversationSeen(c, !remote && !ui.settings && !ui.meeting, markSeen)
  useEffect(() => { if (threadId) void loadThread(threadId).catch((e: Error) => setError(e.message)) }, [threadId])
  useEffect(() => {
    if (!remoteId) return
    const unwatch = botSession.watch(remoteId)
    let active = true
    // A jump loads its own page; a latest-page response must not replace it.
    void Promise.all([botSession.detail(remoteId), locate && (!summaryTarget || page) ? undefined : botSession.page(remoteId, 'latest')]).catch((e: Error) => { if (active) setError(e.message) })
    return () => { active = false; unwatch() }
  }, [remoteId])
  useEffect(() => {
    if (!remoteId || !locate || summaryTarget || lastJump.current === locate.nonce) return
    lastJump.current = locate.nonce
    if (targetFound) return
    let active = true
    void botSession.page(remoteId, 'around', locate.id).catch((e: Error) => { if (active) setError(e.message) })
    return () => { active = false }
  }, [remoteId, locate, summaryTarget, targetFound])
  useEffect(() => {
    if (resultsBot) void botSession.teamWithResults(resultsBot).catch(() => {})
  }, [resultsBot])
  const projectBot = remote?.project_id ? remote.bot_id : undefined
  useEffect(() => { if (projectBot) void botSession.warnings(projectBot) }, [projectBot])
  useEffect(() => {
    if (!remoteId || !searching || !search) return
    let active = true
    setSearchResults([])
    const timer = setTimeout(() => {
      void botApi.messages(remoteId, { q: search }).then((result) => { if (active) setSearchResults(result.messages) }, (e: Error) => { if (active) setError(e.message) })
    }, 150)
    return () => { active = false; clearTimeout(timer) }
  }, [remoteId, searching, search])
  const markVisibleTail = useCallback(() => {
    if (!tailVisible.current || !remoteId || !readSeq || !visible || !hasTail || document.visibilityState !== 'visible') return
    void botSession.markRead(remoteId, readSeq).catch(() => {})
  }, [remoteId, readSeq, visible, hasTail, ui.status])
  const onLatestVisibility = useCallback((inView: boolean) => {
    tailVisible.current = inView
    if (inView && page?.around && serverTail) botSession.resumeAtTail(remoteId, serverTail)
    markVisibleTail()
  }, [markVisibleTail, page?.around, remoteId, serverTail])
  useEffect(() => {
    document.addEventListener('visibilitychange', markVisibleTail)
    return () => document.removeEventListener('visibilitychange', markVisibleTail)
  }, [markVisibleTail])

  async function sendRemote(text: string, attachments: string[] = [], mentions: Mention[] = [], files?: Attachment[], replyTo?: RemoteMessage, deliveryMode?: BotDelivery) {
    const agent = replyTo ? (threadAgent && replyTo.from === `agent:${threadAgent.id}` ? threadAgent : undefined) : selectedAgent
    const modes = deliveryModes(agent?.delivery_modes)
    const delivery = agent ? (runningRecipient(agent.state, agent.phase) ? (deliveryMode && modes.includes(deliveryMode) ? deliveryMode : defaultDelivery(modes)) : modes.includes('queue') ? 'queue' : undefined) : undefined
    if (attachments.length && agent) throw new Error('子 agent 暂不支持附件')
    // A revoked or old agent recipient never falls through to its owning bot.
    if (agentThread && !agent || agent && (!writableAgent(agent) || !delivery)) throw new Error('收件人暂不可用')
    const picked = mentions.find((m) => text === `@${m.name}` || (text.startsWith(`@${m.name}`) && /\s/u.test(text[`@${m.name}`.length] ?? '')))
    const selected = picked && bots.conversations.find((row) => row.project_id === picked.project_id)
    const to = agent ? `agent:${agent.id}` : replyTo ? `bot:${remote!.bot_id}` : recipient ? `bot:${recipient.bot_id}` :
      canRoute && !resendToCurrent && text.startsWith('@') ? (selected ? `bot:${selected.bot_id}` : undefined) : `bot:${remote!.bot_id}`
    const signature = JSON.stringify([text, attachments, to, replyTo?.id, delivery])
    const key = retry.current.get(signature) ?? crypto.randomUUID()
    retry.current.set(signature, key)
    if (retry.current.size > 20) retry.current.delete(retry.current.keys().next().value!)
    try {
      await botSession.send(remoteId, { client_message_id: key, body: text, to, attachment_ids: agent ? undefined : attachments,
        attachmentViews: agent ? undefined : files, reply_to_id: replyTo?.id, delivery })
      retry.current.delete(signature)
      if (!replyTo) { setResendToCurrent(false); setRecipient(undefined); setCandidates([]); setRecipientOpen(false) }
    } catch (e) {
      if (agent && e instanceof ApiError && (e.status === 404 || e.status === 409 || e.code === 'unsupported_delivery')) {
        if (agentThread) void botSession.detail(remoteId, true).catch(() => {})
        else if (remote) void botSession.team(remote.bot_id, true).catch(() => {})
      }
      const options = e instanceof ApiError && e.status === 409 && e.code === 'ambiguous_mention' ? e.details?.candidates : undefined
      if (Array.isArray(options) && options.length) {
        setCandidates(options as BotCandidate[])
        setRecipientOpen(true)
      }
      throw e
    }
  }

  async function earlier() {
    if (loading) return
    setLoading(true); setError('')
    try {
      if (remote) { await botSession.page(remote.id, 'earlier'); return }
      for (const t of c.threads) {
        const first = chat.state.messages[t.id]?.[0]?.seq
        if (exhausted[t.id] || !first || (chat.state.messages[t.id]?.length ?? 0) < initialPage) continue
        const page = await api.messages(t.id, first)
        if (page.messages.length < initialPage) setExhausted((s) => ({ ...s, [t.id]: true }))
        mergeHistory(chat.state, t.id, page.messages)
      }
      chat.emit()
    } catch (e) { setError((e as Error).message) }
    finally { setLoading(false) }
  }

  async function archive() {
    if (!c.project) return
    try { await setArchived(c.project, true); onArchive() }
    catch (e) { setError((e as Error).message) }
  }

  const [stopping, setStopping] = useState(false)
  // The server rechecks ownership and the blocked gate; this only records the stop.
  async function stopAgent() {
    const id = threadAgent?.delegation_id
    if (!threadAgent?.can_stop || !id || stopping) return
    confirmAction('叫停这个任务？', '助手会停下这一轮，已有的改动保留在副本里，不会合并。', '叫停', async () => {
      const signature = JSON.stringify(['stop', id])
      const key = retry.current.get(signature) ?? crypto.randomUUID()
      retry.current.set(signature, key)
      setError(''); setStopping(true)
      try {
        await botSession.send(remoteId, { client_message_id: key, body: '叫停', to: `agent:${threadAgent.id}`, kind: 'stop', delegation_id: id })
        retry.current.delete(signature)
      } finally { setStopping(false); void botSession.detail(remoteId, true).catch(() => {}) }
    })
  }

  const results = remote ? (search ? searchResults.map(toTimelineMessage) : []) : (search ? messages.filter((m) => m.content.toLocaleLowerCase().includes(search.toLocaleLowerCase()) && m.kind !== 'silent' && m.kind !== 'step') : [])
  const count = remote ? !supervisor && limit !== undefined && limit > 0 ? `◐ ${running ?? c.running}/${limit}` : ''
    : limit === undefined ? c.running || '' : `${c.running}/${limit}`
  const unread = remote?.unread_count ?? 0
  const teamItem = remote?.kind === 'agent' ? tasks.find((t) => t.conversationId === remote.id || t.id === remote.subject_id) : undefined
  const threadStatus = threadAgent ? { ...teamItem, state: threadAgent.state, phase: threadAgent.phase, hasTodo: threadAgent.has_todo, idleSince: threadAgent.idle_since } : teamItem
  const threadTodo = taskTodos.get(threadAgent?.task_id ?? teamItem?.id ?? '')
  const askDeadline = [...todoByMessage.values()].find((t) => t.kind === 'ask' && t.conversation_id === remoteId)?.deadline
  const resultId = threadAgent?.result_task_id
  const heading = agentThread ? <BotThreadHeading name={c.bot?.name ?? '主线'} title={teamItem ? helperLabel(teamItem) : c.name} onBack={onBack}
    status={threadStatus && <span className="bc-pill bc-thread-phase"><TaskPhase dot task={threadStatus} deadline={askDeadline} todo={threadTodo} /></span>}
    actions={<><IconButton icon="panel" label="团队栏" className="bc-phone-only" onClick={onTeam} />
      {resultId && <IconButton icon="file" label="文件" onClick={() => onResult(resultId)} />}
      {threadAgent?.can_stop && threadAgent.delegation_id && <IconButton icon="stop" label="叫停" onClick={() => void stopAgent()} disabled={stopping} />}</>}
  /> : <header className="bc-bar bc-chat-header">
    <IconButton icon="previous" label={backLabel} className="bc-phone-only" data-back onClick={onBack} />
    <button type="button" className="bc-chat-title bc-grow" onClick={onProfile} aria-label={`${c.name}资料`}>
      <BotAvatar name={c.name} avatar={c.bot?.avatar} supervisor={supervisor} size="header-size" />
      <span className="bc-ell"><strong>{c.name}</strong><br /><small className="bc-fine">{supervisor ? remote ? '主管' : 'Sous' : '负责人'}{count !== '' && <span className="bc-desktop-only"> · {remote ? count : <span className="bc-inline">{c.running > 0 && <Ring />}{count}</span>}</span>}</small></span>
    </button>
    <div className="bc-chat-actions">
      <button type="button" className="bc-pill bc-team-trigger bc-phone-only" onClick={onTeam} aria-label="团队">{remote && count ? count : <>{!remote && c.running > 0 ? <Ring /> : <Icon name="panel" size={12} />}{count || '团队'}</>}</button>
      <Popover open={searching} onOpenChange={setSearching}>
        <PopoverTrigger asChild><IconButton icon="search" label="搜索本会话" /></PopoverTrigger>
        <PopoverContent align="end" className="bc-popup w-[min(280px,calc(100vw-16px))]">
          <label className="bc-search"><Icon name="search" size={16} /><input type="search" placeholder="搜索" aria-label="搜索本会话内容" value={query} onChange={(e) => setQuery(e.target.value)} /></label>
          {results.map((m) => <button type="button" key={m.id} className="bc-ell" onClick={() => {
            onLocate(!remote && m.kind === 'report' && m.task_id && helpers.tasks[m.task_id] ? `helper-${m.task_id}` : m.id); setSearching(false)
          }}>{firstText(m.content)}</button>)}
          {mayHaveEarlier && <button type="button" onClick={() => void earlier()} disabled={loading}>加载更早的消息</button>}
        </PopoverContent>
      </Popover>
      <IconButton icon="panel" label="团队栏" className="bc-desktop-only" aria-expanded={teamOpen} onClick={onTeam} />
      <Popover>
        <PopoverTrigger asChild><IconButton icon="more" label="更多" /></PopoverTrigger>
        <PopoverContent align="end" className="bc-popup w-[112px]">
          <button type="button" onClick={onProfile}>资料</button>
          <button type="button" aria-pressed={muted} onClick={() => { muteConversation(c.id, !muted); setMuted(!muted) }}>{muted ? '取消静音' : '静音'}</button>
          <button type="button" disabled={!c.project} onClick={() => void archive()}>归档</button>
        </PopoverContent>
      </Popover>
    </div>
  </header>
  const targets = (mention = false) => <Popover>
    <PopoverTrigger asChild>{mention ? <button type="button" className="bc-icon-btn" aria-label="提及子 agent" data-tip="提及子 agent">@</button>
      : <button type="button" className="bc-pill">对 {c.name}</button>}</PopoverTrigger>
    <PopoverContent align={mention ? 'end' : 'start'} side="top" className="bc-popup w-[min(248px,calc(100vw-16px))]" aria-label="收件人">
      <strong className="bc-aux block px-2">对 {c.name}</strong>
      {tasks.map((t) => <button type="button" key={t.id} className="bc-ell" onClick={() => onTask(t.id)}>{helperLabel(t)}</button>)}
      {tasks.length === 0 && <p className="bc-fine px-2 py-1">暂无子 agent</p>}
    </PopoverContent>
  </Popover>
  const available = canRoute ? bots.conversations.flatMap((row) => row.project_id && row.kind === 'main' && !row.archived && !row.read_only ?
    [{ project_id: row.project_id, bot_id: row.bot_id, conversation_id: row.id, name: bots.bots[row.bot_id]?.name ?? row.title }] : []) : []
  function recipientDetails(option: BotCandidate) {
    const project = data?.projects.find((p) => p.id === option.project_id)
    let title = option.project_id
    try {
      if (project?.repo_url) {
        const url = new URL(project.repo_url)
        if (url.hostname) title = `${url.hostname}${url.pathname}`
      }
    } catch { /* Use the stable project id when there is no parseable repository URL. */ }
    return { id: option.bot_id, name: option.name, avatar: bots.bots[option.bot_id]?.avatar, projectId: option.project_id, projectName: project?.name,
      title, hint: title.split('/').filter(Boolean).at(-1) }
  }
  const agentRows = agentChoices.map(({ task, agent }) => {
    const name = helperLabel(task)
    return { id: `agent:${agent.id}`, name, helper: task.helper, choose: () => { setAgentTarget({ id: agent.id, name }); setRecipient(undefined) } }
  })
  function resendRows(message: RemoteMessage): RecipientRow[] {
    const resend = props.onResend
    if (!resend) return []
    const botsToPick = bots.conversations.flatMap(row => {
      if (row.kind !== 'main' || row.archived || row.read_only || message.to.includes(`bot:${row.bot_id}`)) return []
      const bot = bots.bots[row.bot_id]
      if (bot?.archived_at) return []
      return [{ ...recipientDetails({ project_id: row.project_id ?? '', bot_id: row.bot_id, conversation_id: row.id, name: bot?.name ?? row.title }),
        supervisor: bot?.kind === 'supervisor', choose: () => resend(row.id, message.body) }]
    })
    return [...botsToPick, ...tasks.flatMap(task => {
      const agent = agentOf(task), id = task.conversationId
      if (!id || !agent || !writableAgent(agent) || message.to.includes(`agent:${agent.id}`)) return []
      return [{ id: `agent:${agent.id}`, name: helperLabel(task), helper: task.helper, choose: () => resend(id, message.body) }]
    })]
  }
  const recipientName = agentThread ? teamItem ? helperLabel(teamItem) : c.name : agentTarget?.name ?? recipient?.name ?? c.name
  const recipientTrigger = { 'data-recipient-trigger': '', 'aria-haspopup': 'dialog' as const, 'aria-expanded': recipientOpen,
    onClick: () => setRecipientOpen((open) => !open) }
  const approve = (plan: Plan) => onApprove(plan, supervisor ? 'main_chat' : 'plan_page')
  const extras = <>
    {activePlans.filter((t) => t.plan && !t.message).map(({ plan }) => <BotMessageRow key={plan!.id} name={c.name} supervisor={supervisor}>
      <BotPlanCard id={plan!.id} title={plan!.title} plan={plan} onPlan={onPlan} onApprove={approve} />
    </BotMessageRow>)}
    {activePlans.flatMap((t) => t.approval ? [<div className="bc-aligned bc-card bc-message-card" data-locate={t.id} key={t.id} tabIndex={-1}><ApprovalCard approval={t.approval} /></div>] : [])}
  </>
  if (!remote && ui.meeting) return <div className="bc-chat"><MeetingView /></div>
  const source = new Map(stored.map((m) => [m.id, m]))
  const locatedTask = locate && botResultTaskId(undefined, todoByMessage.get(locate.id))
  const locatedAnchor = locate && (followUpAnchor(source.get(locate.id)) || (locatedTask ? anchors.get(chains.root(locatedTask)) : undefined))
  const timelineLocate = locate && locatedAnchor ? { ...locate, id: locatedAnchor } : locate
  const openCollaboration = props.onCollaboration
  const timelineEvents: TimelineEvent[] = []
  if (remote && openCollaboration) {
    const botName = (id: string) => bots.bots[id]?.name ?? id
    const details = bots.collaborations.flatMap(({ id }) => bots.collaborationDetails[id] ? [bots.collaborationDetails[id]] : [])
    for (const event of page?.question_events ?? []) {
      if (event.conversation_id !== remote.id) continue
      const from = collaborationQuestionLevel[event.from_layer], to = collaborationQuestionLevel[event.to_layer]
      timelineEvents.push({ id: `question:${event.question_id}:${event.to_layer}`, at: event.at, seq: 0, content: <EventLine>
        <span className="bc-collab-event">提问已转给{to}（{from} {event.waited_minutes} 分钟未答）</span>
      </EventLine> })
    }
    if (remote.kind === 'main' && supervisor) {
      const separatorRows = [...stored.map((m) => ({ at: m.created_at, seq: m.seq })), ...timelineEvents]
      for (const rows of collaborationSummaryGroups(details, separatorRows)) {
        const { id, at, seq } = rows[0]
        const content = rows.length >= 3 ? <CollaborationSummaries rows={rows} name={botName} returnedTo={locate?.id} onOpen={openCollaboration} /> : undefined
        if (content) timelineEvents.push({ id: `summary:${id}`, at, seq, content })
        else for (const row of rows) timelineEvents.push({ id: `summary:${row.id}`, at: row.at, seq: row.seq,
          content: <CollaborationSummaries rows={[row]} name={botName} returnedTo={locate?.id} onOpen={openCollaboration} /> })
      }
    } else if (remote.kind === 'main') {
      for (const listItem of bots.collaborations) {
        const item = bots.collaborationDetails[listItem.id]?.collaboration ?? listItem
        if (!item.participants.includes(remote.bot_id)) continue
        const other = collaborationPeerId(item, remote.bot_id, bots.bots)
        if (item.legacy_thread_id ? !isCurrentLead(remote.bot_id, bots.bots) : !other) continue
        timelineEvents.push({ id: `start:${item.id}`, seq: 0, at: item.started_at || item.ended_at || 0,
          content: <CollaborationEntry item={item} peer={other ? botName(other) : undefined} onOpen={() => openCollaboration(item.id, remote.bot_id)} /> })
      }
    }
  }
  const boundary = (m: RemoteMessage) => ({ at: m.created_at, seq: m.seq })
  const first = stored[0], last = stored.at(-1)
  const visibleEvents = timelineEvents.filter((event) => (!page?.next_before || !first || compareCollaborationPosition(event, boundary(first)) >= 0)
    && (!page?.around || hasTail || !last || compareCollaborationPosition(event, boundary(last)) <= 0))
  return <ChatView threadId={remoteId || threadId} title={c.name} avatar={null} label={agentThread ? '子 agent 线程' : `${c.name}会话`}
    placeholder={focusInput ? `说说要做什么，${c.bot?.name ?? c.name} 会派给新的助手` : !remote || agentRows.length ? '发消息；@ 子 agent 可以直接对它说' : '发消息'}
    disabled={readOnly || (agentThread && !writableAgent(threadAgent))}
    empty={<p className="bc-fine">{remote && !page && !error ? '正在读取消息…' : '暂无消息'}</p>}
    onSend={async (text, attachments, mentions, files, delivery) => {
      if (remote) return sendRemote(text, attachments, mentions, files, undefined, delivery)
      if (c.id) return sendToProject(c.id, `${c.name} 的对话`, text, undefined, attachments, mentions)
      if (!threadId) throw new Error('主管会话还没准备好，请稍后重试。')
      return (await api.send(threadId, text, withMentions(undefined, mentions), attachments)).topic_id
    }}
    footerNotice={<>{error && !readOnly && <p className="bc-fine mx-4" role="alert">{error}</p>}
      {!remote && workspace?.local_auto_work && desktopPage() && c.id && <AutoProjectStatus id={c.id} generation={workspace.supervisor.generation} />}</>}
    bot={{ header: heading, recipient: remote ? agentThread ? <span className="bc-pill">对 {recipientName}</span>
      : <button type="button" className="bc-pill bc-ell" {...recipientTrigger}>对 {recipientName}</button> : targets(),
      mention: remote ? ((canRoute || agentRows.length > 0) && <button type="button" className="bc-icon-btn" aria-label="选择收件人" {...recipientTrigger}>@</button>) : targets(true),
      resendDraft: props.resendDraft, messages, timelineEvents: visibleEvents, threadIds: c.threads.map((t) => t.id), locate: timelineLocate, focusInput, authoritative: !!remote, answering: isBotThinking(bots, remoteId), agent: selectedAgent,
      recipients: remote && !agentThread ? { open: recipientOpen, setOpen: setRecipientOpen, ambiguous: candidates.length > 0,
        mentions: [...available.map(recipientDetails), ...agentRows],
        rows: [ ...(candidates.length ? [] : [{ id: remote.bot_id, name: c.name, avatar: c.bot?.avatar, supervisor, choose: () => { setRecipient(undefined); setAgentTarget(undefined) } }, ...agentRows]),
          ...(candidates.length ? candidates : available).map((option) => ({ ...recipientDetails(option), choose: () => { setRecipient(option); setAgentTarget(undefined); setCandidates([]) } })),
        ] } : undefined,
      projectMentions: !remote || canRoute || agentRows.length > 0, onDraftChange: () => { if (candidates.length) { setCandidates([]); setRecipientOpen(false) } },
      unread,
      unloadedLatest: !!page?.around && !hasTail,
      loadLatest: page?.around ? async () => {
        try { await botSession.page(remoteId, 'latest') }
        catch (e) { setError((e as Error).message); throw e }
      } : undefined,
      onLatestVisibility: remote ? onLatestVisibility : undefined,
      earlier: <>{mayHaveEarlier && <EventLine><button type="button" disabled={loading} onClick={() => void earlier()}>加载更早的消息</button></EventLine>}</>,
      extra: remote ? <>
        {(readOnly || agentThread) && error && <p className="bc-fine" role="alert">{error}</p>}
        {!page?.around && remote.kind === 'main' && warnings.filter((warning) => !warning.anchor_message_id).map((warning) =>
          <WorkWarning key={warning.id} warning={warning} tasks={tasks} />)}
        {!page?.around && remote.kind === 'main' && tasks.filter((task) => !anchors.has(chains.root(task.id))).map((task) =>
          <HelperStrip key={task.id} task={task} onTask={onTask} disabled={!task.conversationId} remote
            deadline={todos.find((t) => t.remote?.kind === 'ask' && t.remote.conversation_id === task.conversationId)?.remote?.deadline} />)}
      </> : extras,
      content: (item, previous) => {
        if (remote && item.kind === 'message') {
          const m = source.get(item.message.id)
          const prior = previous?.kind === 'message' ? source.get(previous.message.id) : undefined
          const todo = m && todoByMessage.get(m.id)
          const followUp = followUpAnchor(m)
          const followUpRow = m && followUps.rows.get(m.id)
          const anchoredTask = m?.kind === 'delegate' && !followUp ? taskOf(m) : undefined
          const represented = botResultTaskId(m, todo) ?? anchoredTask
          const taskId = represented && chains.current(represented)
          const rootTaskId = represented && chains.root(represented)
          const taskTodo = taskId ? taskTodos.get(taskId) : undefined
          const failure = m?.from === 'user' ? m.model_failure : undefined
          const modelFailure = m && failure ? {
            recipient: `bot:${remote.bot_id}`, turnNo: failure.turn_no, retryable: failure.retryable === true, reason: failure.reason,
            cause: failure.cause, httpStatus: failure.http_status, retryAttempt: failure.retry_attempt, retryExhausted: failure.retry_exhausted,
            onModelSettings: readOnly ? undefined : openSupervisorSettings,
            onRetry: !readOnly && failure.retryable === true ? () => botSession.retryMessage(remote.id, m.id, failure.turn_no) : undefined,
            onTeam: () => { if (!teamOpen) onTeam() },
          } : undefined
          const grouped = !!prior && prior.from === (m?.from ?? live?.from) && prior.legacy === (m?.legacy ?? false) &&
            isBotTimelineRow(prior, todoByMessage.get(prior.id), followUpAnchor(prior)) && (!m || (isBotTimelineRow(m, todo, followUp) && !partMarkers.has(m.seq) && !m.handoff?.by))
          return <>
            {m && partMarkers.get(m.seq)?.map((label) => <EventLine key={label}>{label}</EventLine>)}
            {(!followUp || followUpRow) && <BotTimelineMessage key={item.message.id} message={item.message} remote={m} sender={bots.bots[m?.from.slice(4) ?? live?.from.slice(4) ?? ''] ?? c.bot}
              names={bots.bots} teamItem={teamItem} grouped={grouped} modelFailure={modelFailure}
              answer={m && stored.find((r) => r.from === 'user' && r.reply_to_id === m.id)?.body}
              readOnly={readOnly || (agentThread && !writableAgent(threadAgent))} todo={todo} taskTodo={taskTodo} stopped={m && bots.stoppedAsks[remoteId]?.has(m.id)}
              result={taskId ? resultItems.find((item) => item.task_id === taskId) : undefined}
              cardTaskId={rootTaskId} currentTaskId={taskId}
              task={anchoredTask ? tasks.find((t) => t.id === taskId) : undefined}
              report={taskId ? latestTaskReport(stored, taskId) : undefined}
              followUp={followUpRow} onLocate={onLocate}
              note={m?.note_id ? notes.get(m.note_id) : undefined}
              warnings={warnings} onReply={m ? (text) => sendRemote(text, [], [], undefined, m) : undefined} onPlan={onPlan} onApprove={approve}
              resendRows={m?.receipts.some(r => r.state === 'undelivered' && r.reason === 'stopped') ? resendRows(m) : undefined}
              onModelSettings={readOnly ? undefined : openSupervisorSettings}
              onRetryRelay={readOnly ? undefined : (relay, turnNo) => botSession.retryMessage(relay.conversation_id, relay.message_id, turnNo)}
              onJump={onJump} supervisorMain={supervisorMain} onResult={onResult} onAccess={onAccess} />}
            {m && warnings.filter((warning) => warning.anchor_message_id === m.id).map((warning) => <WorkWarning key={warning.id} warning={warning} tasks={tasks} />)}
          </>
        }
        if (item.kind === 'run') return <div className="bc-aligned" data-locate={`run-${item.run.run.id}`} tabIndex={-1}><RunChip view={item.run} nodeName={() => '机器'} /></div>
        if (item.kind === 'task') {
          const t = helpers.tasks[item.id]
          const report = latestReport(messages, item.id)
          if (!t) return report ? <BotMessage message={report} messages={messages} name={c.name} supervisor={!c.id} grouped={false} onPlan={onPlan} onApprove={approve} /> : null
          const finished = ['done', 'merged', 'discarded'].includes(t.state)
          return <div data-locate={`helper-${t.id}`} tabIndex={-1} className="bc-message-wrap bc-helper-message">
            <HelperStrip task={t} onTask={onTask} />
            {finished && <BotMessageRow name={c.name} supervisor={supervisor}><article className="bc-card bc-message-card">
              <strong className="bc-inline"><Icon name="report-solid" size={16} />{t.title}</strong>
              {t.changes !== undefined && <ResultFileCount count={t.changes} />}
              <div className="bc-actions"><span className="bc-grow">{t.state === 'merged' && <span className="bc-pill">已合并</span>}</span><button type="button" className="bc-btn" onClick={() => onResult(t.id)}>详情</button></div>
            </article></BotMessageRow>}
          </div>
        }
        const m: Message = item.message
        const grouped = previous?.kind === 'message' && isLegacyBotRow(previous.message) && isLegacyBotRow(m) && previous.message.thread_id === m.thread_id
        return <Appear fresh={m.created_at > Date.now() - 1500}>
          <BotMessage message={m} messages={messages} name={c.name} supervisor={!c.id} grouped={grouped}
            plan={plans.find((p) => p.id === m.source?.plan_id)} onPlan={onPlan} onApprove={approve} />
        </Appear>
      },
    }} />
}

function HelperStrip({ task, onTask, disabled, remote, deadline }: { task: TeamTask; onTask: (id: string) => void; disabled?: boolean; remote?: boolean; deadline?: number }) {
  return <button type="button" className="bc-thread-strip bc-aligned bc-aux" disabled={disabled} onClick={() => onTask(task.id)}>
    <HelperAvatar name={task.helper} /><span className="bc-ell">{helperLabel(task)}</span><small className="bc-thread-status bc-fine">
      {remote ? <TaskPhase task={task} deadline={deadline} hideUnknown={!task.agentId && !task.deliveryModes && !task.phase} /> : <HelperStatus task={task} short />}
    </small>
  </button>
}
