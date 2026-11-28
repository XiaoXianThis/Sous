import { lazy, Suspense, useEffect, useRef, useState, type CSSProperties } from 'react'
import { api } from '../lib/api'
import { go, followHash, loadInbox, loadOverview, loadThread, ui, useChat, useSeen, useUi, useWb } from '../lib/app'
import { botConversation, botTodos, conversations, isSupervisor, retryInstallLabel, todosOf, TODO_GROUPS, useConversationsData, type Conversation, type Todo } from '../lib/bot-chat'
import { botApi, type BotCollaborationQuestion, type BotConversation, type BotMachine, type BotQuotaPool, type BotTodo } from '../lib/bot-api'
import { collaborationPeerId, isCurrentLead } from '../lib/bot-collaboration'
import { CollaborationQuestionTimer, CollaborationThread, collaborationSummaryAnchor } from './BotCollaboration'
import { QuotaTable } from './BotWorkParts'
import { highestTaskCategory, statusCategory } from '../lib/bot-work-view'
import { botSession, useBotSession } from '../lib/bot-session'
import { firstText } from '../lib/chat-view'
import { setBadge } from '../lib/desktop-bridge'
import { useDirectWorkspace } from '../lib/direct-workspace'
import { helperState, loadHelper, refreshHelper, useHelpers, useHelperSync } from '../lib/helper-tasks'
import { usePhone } from '../lib/phone'
import { focus, useFocus } from '../lib/project-focus'
import { home } from '../lib/route'
import { useTheme } from '../lib/theme'
import { topicsApi } from '../lib/topics-plans'
import { BotDialog, PlanDialog, ProfileDialog, ResultDialog, type ProfileTab } from './BotDialogs'
import { botTeamTask, teamTasksOf, type TeamTask } from '../lib/bot-scene'
import { BotAvatar, clock, IconButton, ReorderRows, Ring } from './BotParts'
import BotTeam, { QuotaRows } from './BotTeam'
import BotThread from './BotThread'
import ChatPanel from './ChatPanel'
import Icon from './Icon'
import MergeTodoRow from './MergeTodoRow'
import { RetryReviewScope } from './RetryReviewAction'
import ProjectEditor from './ProjectEditor'
import RunSheet from './RunSheet'
import { Popover, PopoverContent, PopoverTrigger } from './ui/popover'

const Dispatch = lazy(() => import('./Dispatch'))
const SettingsModal = lazy(() => import('./SettingsModal'))
const NotesDialog = lazy(() => import('./NotesDialog'))
const TaskView = lazy(() => import('./TaskView'))

const tabs = [['chat', 'chat', '消息'], ['todo', 'todo', '待办'], ['scene', 'scene', '现场']] as const
type Page = (typeof tabs)[number][0]
type Modal = { kind: 'profile'; project: string; bot?: string; tab: ProfileTab; topic?: string } | { kind: 'plan'; id: string }
  | { kind: 'result'; id: string; botId?: string; pending?: boolean; review?: boolean } | { kind: 'new' }

function useWide() {
  const [wide, setWide] = useState(() => typeof matchMedia !== 'undefined' && matchMedia('(min-width: 1100px)').matches)
  useEffect(() => {
    if (typeof matchMedia === 'undefined') return
    const mq = matchMedia('(min-width: 1100px)')
    const change = () => setWide(mq.matches)
    mq.addEventListener('change', change)
    return () => mq.removeEventListener('change', change)
  }, [])
  return wide
}

function RailQuota({ data, pools, machine, settings }: { data?: ReturnType<typeof useWb>['data']; pools?: BotQuotaPool[]; machine?: BotMachine; settings?: () => void }) {
  const [open, setOpen] = useState(false)
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined)
  const cancel = () => clearTimeout(timer.current)
  const closeSoon = (e: React.PointerEvent) => {
    if (e.pointerType !== 'mouse') return
    cancel(); timer.current = setTimeout(() => setOpen(false), 160)
  }
  useEffect(() => () => clearTimeout(timer.current), [])
  if (pools?.length === 0) return null
  return <Popover open={open} onOpenChange={setOpen}>
    <PopoverTrigger asChild><button type="button" className="bc-rail-item bc-quota-rail" aria-label="额度" data-tip="额度"
      data-cooldown={pools?.some((p) => p.state === 'cooldown') ? '' : undefined}
      onPointerEnter={(e) => { if (e.pointerType === 'mouse') { cancel(); setOpen(true) } }} onPointerLeave={closeSoon}><Icon name="quota" size={20} /></button></PopoverTrigger>
    <PopoverContent side="right" align="end" className={pools ? 'bc-popup bc-quota-popup' : 'bc-popup w-[264px]'} onOpenAutoFocus={(e) => e.preventDefault()}
      onPointerEnter={cancel} onPointerLeave={closeSoon}>
      {pools ? <><QuotaTable pools={pools} machine={machine} />
        {settings && <p className="bc-fine mt-2">上限在 <button type="button" className="link" onClick={() => { setOpen(false); settings() }}>设置 · 额度</button> 里调</p>}
      </> : <QuotaRows data={data ?? null} />}
    </PopoverContent>
  </Popover>
}

export default function Shell({ onLogout }: { onLogout: () => void }) {
  const phone = usePhone()
  const wide = useWide()
  const chat = useChat()
  const state = useUi()
  const wb = useWb()
  const helperStore = useHelpers()
  const workspace = useDirectWorkspace()
  const projectFocus = useFocus()
  const seen = useSeen()
  useTheme()
  const bot = useBotSession()
  const { plans, setPlans } = useConversationsData(wb.data?.projects ?? [], chat.threads, !bot.enabled)
  const tasks = bot.enabled ? [] : Object.values(helperStore.tasks)
  useHelperSync([], chat.tasksRev, !bot.enabled)
  const all = bot.enabled ? bot.conversations.map((c) => botConversation(c, bot.bots, wb.data?.projects ?? []))
    : conversations(wb.data?.projects ?? [], chat.threads, chat.messages, seen.bySeq, tasks)
  const todos = bot.enabled ? botTodos(bot.todos?.todos ?? [], all) : todosOf(all, chat.messages, plans, wb.inbox, wb.data)
  const [project, setProject] = useState('')
  const [helper, setHelper] = useState('')
  const [collaboration, setCollaboration] = useState<{ id: string; owner: string; parent: string; route: string; summaryId?: string; locate?: { id: string; nonce: number } }>()
  const [phoneList, setPhoneList] = useState(true)
  const [team, setTeam] = useState<boolean>()
  const [mobileTeam, setMobileTeam] = useState(false)
  const [modal, setModal] = useState<Modal | null>(null)
  const [query, setQuery] = useState('')
  const [startTask, setStartTask] = useState(0)
  const [resendDraft, setResendDraft] = useState<{ id: string; text: string; consume: () => void }>()
  const [locate, setLocate] = useState<{ id: string; nonce: number; highlightEvent?: boolean }>()
  const [taskClosed, setTaskClosed] = useState('')
  const [botError, setBotError] = useState('')
  const [todoLoading, setTodoLoading] = useState(false)
  const [installRetries, setInstallRetries] = useState<Record<string, { pending: boolean; failedRevision?: number }>>({})
  const [searchResult, setSearchResult] = useState<{ query: string; rows: BotConversation[] }>()
  const route = state.route
  const page: Page = route.view === 'system' ? 'scene' : route.view === 'inbox' ? 'todo' : 'chat'
  const remoteId = bot.enabled ? (route.view === 'conversation' ? route.id : route.view === 'inbox' ? project : '') : ''
  const remote = bot.conversations.find((item) => item.id === remoteId) ?? bot.details[remoteId]?.conversation
  const pendingConversation = !!remoteId && !remote
  const projectRow = route.view === 'project' ? all.find((row) => bot.enabled ? row.remote?.project_id === route.id : row.id === route.id) : undefined
  const c: Conversation = (remote ? botConversation(remote, bot.bots, wb.data?.projects ?? []) : projectRow ?? all.find((item) => item.id === project))
    ?? all[0] ?? { id: '', name: '主管', threads: [], time: 0, unread: 0, running: 0 }
  const supervisor = isSupervisor(c)
  const botId = c.remote?.bot_id ?? ''
  const botTeam = bot.teams[botId]
  const teamTasks = bot.enabled ? (botTeam?.items ?? []).map(botTeamTask) : teamTasksOf(c.id, tasks)
  // The legacy workstation serializes per project copy. In Bot mode zero is
  // the reported absence of an execution grant, not a default legacy slot.
  const limit = bot.enabled ? botTeam?.max_parallel : c.id && workspace?.local_auto_work ? 1 : undefined
  const teamOpen = !phone && (team ?? wide)
  const leadRows = bot.enabled && supervisor ? bot.conversations.filter((row) => row.kind === 'main' && row.project_id && !row.archived) : []
  const leads = leadRows.map((row) => {
    const lead = bot.bots[row.bot_id]
    return { id: row.id, name: lead?.name ?? row.title, avatar: lead?.avatar, running: row.running_count, limit: bot.teams[row.bot_id]?.max_parallel }
  })
  const busyLeads = leadRows.filter((row) => row.running_count > 0).map((row) => row.bot_id).sort().join(',')
  const botName = (id: string) => bot.bots[id]?.name ?? all.find((row) => row.remote?.bot_id === id)?.name ?? id
  const leadMain = (id: string) => all.find((row) => row.remote?.bot_id === id && row.remote.kind === 'main')
  const currentCollaboration = collaboration?.route === `${route.view}:${route.id}` && collaboration.parent === c.id ? collaboration : undefined
  const collaborationDetail = currentCollaboration && bot.collaborationDetails[currentCollaboration.id]
  const collaborationItem = collaborationDetail?.collaboration ?? bot.collaborations.find((item) => item.id === currentCollaboration?.id)
  const candidateOwner = currentCollaboration && leadMain(currentCollaboration.owner)
  const collaborationOwner = currentCollaboration && candidateOwner && !candidateOwner.remote?.archived &&
    isCurrentLead(currentCollaboration.owner, bot.bots) ? candidateOwner : undefined
  const collaborationPeer = collaborationItem && currentCollaboration && collaborationPeerId(collaborationItem, currentCollaboration.owner, bot.bots)
  const supervisorCollaborationIds = supervisor && page === 'chat' ? bot.collaborations.filter((item) => !item.legacy_thread_id).map((item) => item.id).join(',') : ''
  const queueIds = bot.collaborations.length && (teamOpen || mobileTeam) ? [...new Set([botId, ...leadRows.map((row) => row.bot_id)])].filter(Boolean).join(',') : ''
  const collaborationTodos: (Todo & { question: BotCollaborationQuestion })[] = page === 'todo' ? (bot.openQuestions ?? []).flatMap((listed) => {
    const scoped = listed.collaboration_id ? bot.collaborationQuestions[listed.collaboration_id]?.find((row) => row.id === listed.id) : undefined
    const question = scoped && scoped.updated_at > listed.updated_at ? scoped : listed
    if (question.status !== 'open' || question.holder_layer === 'user' || todos.some(({ remote }) => remote?.kind === 'ask' &&
      (remote.source_id === question.id || remote.message_id === question.id || (question.user_message_id && remote.message_id === question.user_message_id)))) return []
    const source = bot.conversations.find((row) => row.id === question.conversation_id) ?? bot.details[question.conversation_id]?.conversation
    return [{ id: `collaboration-ask:${question.id}`, title: question.summary || '提问', question, group: '提问' as const, icon: 'ask', at: question.created_at, project: leadMain(source?.bot_id ?? question.from)?.id ?? '' }]
  }).sort((a, b) => b.at - a.at) : []
  const unread = all.reduce((n, row) => n + row.unread, 0)
  const search = query.trim()
  const searchRows = bot.enabled && search && searchResult?.query === search ? searchResult.rows : []

  useEffect(() => {
    if (!remoteId || remote) return
    let live = true
    setBotError('')
    void botSession.detail(remoteId).catch((e: Error) => { if (live) setBotError(e.message) })
    return () => { live = false }
  }, [remoteId, !!remote])
  useEffect(() => { if (bot.enabled) void botSession.collaborations().catch(() => {}) }, [bot.enabled])
  useEffect(() => {
    for (const id of supervisorCollaborationIds.split(',').filter(Boolean)) {
      if (!botSession.state.collaborationDetails[id]) void botSession.collaboration(id).catch(() => {})
    }
  }, [supervisorCollaborationIds])
  useEffect(() => { if (bot.enabled && page === 'todo') void botSession.openQuestions().catch(() => {}) }, [bot.enabled, page])
  useEffect(() => {
    for (const id of queueIds.split(',').filter(Boolean)) void botSession.collaborationQueue(id).catch(() => {})
  }, [queueIds])
  const extendedTeam = !!(botTeam?.machine || botTeam?.waiting_counts || botTeam?.items.some((item) => item.agent_id))
  useEffect(() => {
    if (botId) void botSession.team(botId).catch((e: Error) => setBotError(e.message))
  }, [botId])
  useEffect(() => { if (bot.enabled) void botSession.quota() }, [bot.enabled])
  useEffect(() => { if (botId && extendedTeam) void botSession.teamWithResults(botId).catch(() => {}) }, [botId, extendedTeam])
  useEffect(() => {
    for (const id of busyLeads.split(',').filter(Boolean)) {
      if (!botSession.state.teams[id]) void botSession.team(id).catch(() => {})
    }
  }, [busyLeads])
  useEffect(() => {
    if (!bot.enabled || !search) return
    let live = true
    const timer = setTimeout(() => {
      void (async () => {
        const rows: BotConversation[] = []
        let cursor: string | undefined
        do {
          const result = await botApi.conversations({ q: search, include_archived: '1', cursor })
          rows.push(...result.conversations); cursor = result.next_cursor
        } while (live && cursor)
        if (live) setSearchResult({ query: search, rows })
      })().catch((e: Error) => { if (live) setBotError(e.message) })
    }, 150)
    return () => { live = false; clearTimeout(timer) }
  }, [bot.enabled, search, bot.conversations])

  useEffect(() => {
    const onHash = () => { void followHash(location.hash).catch(() => {}) }
    onHash()
    addEventListener('hashchange', onHash)
    const onSW = (e: MessageEvent) => {
      if (e.data?.type === 'open' && typeof e.data.url === 'string') void followHash(new URL(e.data.url, location.origin).hash).catch(() => {})
    }
    navigator.serviceWorker?.addEventListener('message', onSW)
    return () => {
      removeEventListener('hashchange', onHash)
      navigator.serviceWorker?.removeEventListener('message', onSW)
    }
  }, [])

  useEffect(() => {
    const shortcut = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.shiftKey && e.key.toLowerCase() === 'n') {
        e.preventDefault(); ui.state.notesOpen = true; ui.emit()
      }
    }
    window.addEventListener('keydown', shortcut)
    return () => window.removeEventListener('keydown', shortcut)
  }, [])

  useEffect(() => {
    const timer = setTimeout(() => { void loadOverview(); if (!bot.enabled) void loadInbox() }, 150)
    return () => clearTimeout(timer)
  }, [bot.enabled, chat.tasksRev, chat.nodesRev, chat.inboxRev, chat.runsRev])
  useEffect(() => { setBadge(unread) }, [unread])

  useEffect(() => {
    if (route.view === 'project' || route.view === 'conversation') { setProject(route.id); setPhoneList(false) }
    else if (route.view === 'supervisor') { setProject(''); setPhoneList(false) }
    else if (route.view === 'inbox' || route.view === 'overview' || route.view === 'projects') {
      setPhoneList(true); setHelper(''); setMobileTeam(false); setLocate(undefined)
      if (route.view !== 'inbox') setProject('')
    }
    if (route.view === 'task') setTaskClosed('')
  }, [route.view, route.id])

  // Push links and links in existing cards still open the matching conversation.
  useEffect(() => {
    if (!state.openProject) return
    const id = state.openProject
    ui.state.openProject = ''
    ui.state.openProjectChat = false
    ui.emit()
    setProject(id); setHelper(''); setPhoneList(false); setLocate(undefined)
    if (projectFocus.project === id) {
      if (projectFocus.plan) setModal({ kind: 'plan', id: projectFocus.plan })
      else if (projectFocus.section) setModal({ kind: 'profile', project: id, bot: bot.conversations.find((row) => row.project_id === id)?.bot_id, tab: projectFocus.section === 'inbox' ? 'signals' : 'topics', topic: projectFocus.topic })
      Object.assign(focus.state, { project: '', section: '', topic: '', plan: '' }); focus.emit()
    }
    go({ view: 'project', id })
  }, [state.openProject, projectFocus.project, projectFocus.section, projectFocus.topic, projectFocus.plan])
  useEffect(() => {
    if (bot.enabled || (!state.openTopic && !state.meeting)) return
    setPhoneList(false)
    if (state.openTopic) {
      const message = Object.values(chat.messages).flat().find((m) => m.topic_id === state.openTopic)
      if (message) {
        setLocate({ id: message.id, nonce: Date.now() })
        ui.state.openTopic = ''; ui.emit()
      }
    }
  }, [state.openTopic, state.meeting, chat.lastSeq, chat.messages])

  function showPage(next: Page) {
    setCollaboration(undefined)
    setHelper(''); setStartTask(0); setPhoneList(true); setMobileTeam(false); setLocate(undefined)
    if (ui.state.settings || ui.state.meeting) { ui.state.settings = ''; ui.state.meeting = ''; ui.emit() }
    go(next === 'chat' ? home : { view: next === 'todo' ? 'inbox' : 'system', id: '' })
  }
  function showConversation(id: string, message?: string, highlightEvent?: boolean) {
    setCollaboration(undefined)
    setProject(id); setHelper(''); setStartTask(0); setPhoneList(false); setMobileTeam(false); setBotError('')
    setLocate(message ? { id: message, nonce: Date.now(), highlightEvent } : undefined)
    if (ui.state.meeting) { ui.state.meeting = ''; ui.emit() }
    if (bot.enabled) go({ view: 'conversation', id })
    else if (id) go({ view: 'project', id })
    else go({ view: 'supervisor', id: '' })
  }
  function showProjectConversation(id: string) {
    if (!bot.enabled) { showConversation(id); return }
    const row = all.find((item) => id ? item.remote?.project_id === id : isSupervisor(item))
    if (row) showConversation(row.id)
    else if (id) { // ProjectEditor just created it; refresh the Bot projection before navigating.
      void botSession.list(true).then(() => {
        const target = botSession.state.conversations.find((item) => item.project_id === id)
        if (target) showConversation(target.id)
      }).catch((e: Error) => setBotError(e.message))
    }
  }
  function showCollaboration(id: string, owner: string, { message, summaryId }: { message?: string; summaryId?: string } = {}) {
    setCollaboration({ id, owner, parent: c.id, route: `${route.view}:${route.id}`, summaryId, locate: message ? { id: message, nonce: Date.now() } : undefined })
    setPhoneList(false); setMobileTeam(false)
    void botSession.collaboration(id).catch(() => {})
    const item = bot.collaborations.find((row) => row.id === id)
    if (!item?.legacy_thread_id) void botSession.collaborationQuestions(id).catch(() => {})
  }
  const todoNavigation = useRef(0)
  async function openTodo(item: Todo & { question?: BotCollaborationQuestion }) {
    const navigation = ++todoNavigation.current
    if (item.question) {
      const { collaboration_id, conversation_id, from, id } = item.question
      if (collaboration_id) showCollaboration(collaboration_id, from, { message: id })
      else {
        setCollaboration(undefined); setProject(conversation_id); setHelper(''); setStartTask(0); setPhoneList(false); setBotError('')
        setLocate({ id, nonce: Date.now() })
      }
      return
    }
    setCollaboration(undefined)
    const remoteTodo = item.remote
    if (remoteTodo?.kind === 'blocked_work') {
      if (remoteTodo.action?.type === 'open_helper_settings') { openSettings('model:helpers'); return }
      if (remoteTodo.action?.type !== 'open_task') { showPage('chat'); return }
      if (remoteTodo.conversation_id && remoteTodo.message_id) {
        showConversation(remoteTodo.conversation_id, remoteTodo.message_id, true)
        return
      }
      // Resolve the task to a visible child ID; a task ID is never a conversation ID.
      const from = location.hash
      const taskId = remoteTodo.action.object_id
      const stillSelecting = () => from === location.hash && navigation === todoNavigation.current && botSession.state.enabled
      const child = () => [botSession.state.teams[remoteTodo.bot_id], botSession.state.teamsWithResults[remoteTodo.bot_id]]
        .flatMap((team) => team?.items ?? []).find((task) => task.task_id === taskId && task.conversation_id)?.conversation_id
      if (!child()) await botSession.team(remoteTodo.bot_id).catch(() => {})
      if (stillSelecting() && !child()) await botSession.teamWithResults(remoteTodo.bot_id).catch(() => {})
      if (!stillSelecting()) return
      const id = child()
      if (id) showConversation(id)
      else showPage('chat')
      return
    }
    setProject(remoteTodo?.conversation_id ?? item.project); setHelper(''); setStartTask(0); setPhoneList(false); setBotError('')
    setLocate({ id: remoteTodo?.message_id ?? (item.plan ? `plan-${item.plan.id}` : item.id), nonce: Date.now() })
    if (item.thread) void loadThread(item.thread).catch(() => {})
  }
  const completedTasks = extendedTeam ? (bot.teamsWithResults[botId]?.items ?? []).filter((t) => statusCategory(t.state, t.phase, t.has_todo) === '完成').map(botTeamTask) : []
  function showHelper(id: string, items: TeamTask[] = [...teamTasks, ...completedTasks]) {
    if (bot.enabled) {
      const child = items.find((t) => t.id === id)?.conversationId
      if (child) showConversation(child)
      return
    }
    setMobileTeam(false); setPhoneList(false); setHelper(id); setStartTask(0); setLocate(undefined)
    void loadHelper(id)
  }
  async function retryInstall(todo: BotTodo) {
    if (!todo.revision || installRetries[todo.id]?.pending) return
    const revision = todo.revision
    setInstallRetries((current) => ({ ...current, [todo.id]: { pending: true } }))
    let failedRevision: number | undefined
    try { await botApi.retryInstall(todo.source_id, revision) }
    catch {
      failedRevision = revision
      void botSession.todos(false, true).catch(() => {})
    }
    finally { setInstallRetries((current) => ({ ...current, [todo.id]: { pending: false, failedRevision } })) }
  }
  const close = () => setModal(null)
  const profile = () => {
    setMobileTeam(false)
    const show = () => setModal({ kind: 'profile', project: c.remote?.project_id ?? (bot.enabled ? '' : c.id), bot: c.remote?.bot_id, tab: 'bio' })
    if (botId && !c.bot) void botSession.profile(botId).then(show, (e: Error) => setBotError(e.message))
    else show()
  }
  const showPlan = (id: string) => setModal({ kind: 'plan', id })
  const showResult = (id: string) => {
    const target: Modal = { kind: 'result', id, botId: botId || undefined, pending: bot.enabled }
    setModal(target)
    if (bot.enabled) void refreshHelper(id).then(
      () => setModal((current) => current === target ? { ...target, pending: false } : current),
      (e: Error) => { setModal((current) => current === target ? null : current); setBotError(e.message) },
    )
  }
  async function reviewTodo(candidateId: string, owner: string, review = false) {
    await refreshHelper(candidateId)
    setModal({ kind: 'result', id: candidateId, botId: owner, review })
  }
  function showAccess(id: string) {
    void Promise.all([api.approvals(), loadHelper(id)]).then(([{ approvals }]) => {
      const approval = approvals.find((a) => a.id === id && a.review === 'user')
      if (approval) { ui.state.runSheet = approval.run_id; ui.emit() }
      else if (helperState().tasks[id]?.state === 'awaiting_confirm') setModal({ kind: 'result', id })
      else setBotError('这个授权已变化，请查看最新待办。')
    }, (e: Error) => setBotError(e.message))
  }
  const openSettings = (key = 'home') => { ui.state.settings = key; ui.emit() }
  const showNotes = () => { ui.state.notesOpen = true; ui.emit() }
  const selectedHelper = helperStore.tasks[helper]
  const modalTask = modal?.kind === 'result' && !modal.pending ? helperStore.tasks[modal.id] : undefined
  const mobileList = phone && phoneList && !state.meeting
  const todoCount = bot.enabled ? Object.values(bot.todos?.counts ?? {}).reduce((n, count) => n + count, 0) : todos.length
  const showTeam = () => phone ? setMobileTeam(true) : setTeam(!teamOpen)
  const teamProps = {
    name: c.bot?.name ?? c.name, supervisor, avatar: c.bot?.avatar, tasks: teamTasks, data: bot.enabled ? null : wb.data, limit, running: botTeam?.running_count,
    pools: botTeam?.pools, machine: botTeam?.machine, finished: completedTasks, todos: bot.todos?.todos,
    collaborationQueues: queueIds.split(',').filter(Boolean).map((id) => ({ id, name: botName(id), count: bot.collaborationQueues[id] ?? 0 })),
    onClose: () => phone ? setMobileTeam(false) : setTeam(false), onTask: showHelper, onProfile: profile, remote: bot.enabled, leads, onLead: showConversation,
    onNew: bot.enabled && !extendedTeam ? undefined : () => {
      if (c.remote?.kind === 'agent' && c.remote.parent_id) showConversation(c.remote.parent_id)
      else { setMobileTeam(false); setHelper(''); setPhoneList(false) }
      setStartTask(Date.now())
    },
    onScene: () => { setMobileTeam(false); const id = c.remote?.project_id ?? (bot.enabled ? '' : c.id); go({ view: 'system', id: id ? `project:${id}` : '' }) },
  }
  const needle = search.toLocaleLowerCase()
  const archivedMatches = !bot.enabled && search ? wb.data?.projects.filter((p) => p.archived_at && p.name.toLocaleLowerCase().includes(needle)) ?? [] : []
  const rows = bot.enabled ? (search ? searchRows.map((row) => botConversation(row, bot.bots, wb.data?.projects ?? [])) : all)
    : all.filter((row) => !search || `${row.name} ${row.last?.content ?? ''}`.toLocaleLowerCase().includes(needle))
  const navButton = (key: Page, icon: string, label: string, mobile: boolean) => <button type="button" key={key}
    className={mobile ? 'tabbar-item' : 'bc-rail-item'} aria-current={page === key && (!mobile || !state.settings) ? 'page' : undefined}
    aria-label={label} data-tip={label} onClick={() => showPage(key)}>
    <Icon name={icon} size={20} />{mobile && <span>{label}</span>}
    {key === 'todo' && !!todoCount && <span className="bc-badge" aria-label={`${todoCount} 项待办`}>{todoCount > 99 ? '99+' : todoCount}</span>}
  </button>
  const me = (mobile: boolean) => <button type="button" className={mobile ? 'tabbar-item' : 'bc-rail-item'} aria-label="我" data-tip="我" aria-current={mobile && state.settings ? 'page' : undefined} onClick={() => openSettings()}>
    <BotAvatar name="我" />{mobile && <span>我</span>}
  </button>
  const tabIndex = state.settings ? 3 : tabs.findIndex(([key]) => key === page)

  return <RetryReviewScope>
    <div className="bc-shell" data-settings={state.settings ? '' : undefined}>
      <nav className="bc-rail" aria-label="主导航">
        {tabs.map(([key, icon, text]) => navButton(key, icon, text, false))}
        <button type="button" className="bc-rail-item" aria-label="记事本" data-tip="记事本" onClick={showNotes}><Icon name="note" size={20} /></button>
        <span className="bc-grow" />
        {bot.enabled ? <RailQuota pools={bot.quotaPools} machine={botTeam?.machine} settings={() => openSettings('quota')} /> : <RailQuota data={wb.data} />}
        <button type="button" className="bc-rail-item" aria-label="设置" data-tip="设置" onClick={() => openSettings()}><Icon name="settings" size={20} /></button>
        {me(false)}
      </nav>
      {page === 'scene' ? <main className="bc-scene" aria-label="现场"><Suspense fallback={null}><Dispatch trace={route.id} onConversation={showProjectConversation} onHelper={(projectId, taskId) => {
        if (bot.enabled) {
          const row = bot.conversations.find((item) => item.project_id === projectId)
          const items = row ? bot.teams[row.bot_id]?.items.map(botTeamTask) ?? [] : []
          showHelper(taskId, items)
        } else { showConversation(projectId); showHelper(taskId) }
      }} /></Suspense></main> : <>
        {(!phone || mobileList) && <aside className="bc-list" data-kind={page} aria-label={page === 'chat' ? '会话列表' : '待办'}>
          {page === 'chat' ? <><h1 className="bc-phone-only bc-list-headline">消息</h1><header className="bc-bar bc-list-bar">
            <label className="bc-search bc-grow"><Icon name="search" size={16} /><input type="search" placeholder="搜索" aria-label="搜索会话" value={query} onChange={(e) => setQuery(e.target.value)} /></label>
            <IconButton icon="plus" label="新建项目" onClick={() => setModal({ kind: 'new' })} />
          </header></> : <header className="bc-bar bc-list-bar"><h1>待办</h1></header>}
          <ReorderRows>
            {page === 'chat' ? rows.map((row) => {
              const pinned = isSupervisor(row)
              const category = row.remote?.project_id ? highestTaskCategory(row.remote.task_states) : undefined
              const taskRow = !!row.remote?.project_id
              const pending = row.remote ? row.remote.needs_user_count > 0 : todos.some((t) => t.project === row.id)
              const summary = row.last && firstText(row.last.content)
              return <div key={row.id} data-bot-row={row.id}>
                <button type="button" className="bc-row" aria-current={!phone && row.id === c.id} onClick={() => showConversation(row.id)}>
                  <BotAvatar name={row.name} avatar={row.bot?.avatar} size="list-size" supervisor={pinned} running={!taskRow && row.running > 0} waiting={!taskRow && pending} />
                  <span className="bc-row-copy"><span className="bc-row-line"><span className="bc-ell"><strong>{row.name}</strong>{pinned && <> <small className="bc-fine">{row.remote ? '主管' : 'Sous'}</small></>}</span><time className="bc-fine">{clock(row.time, true)}</time></span>
                    <span className="bc-row-line"><span className="bc-aux bc-ell">{row.last?.kind === 'ask' && pending && <span className="bc-list-prefix"><Icon name="ask" size={12} /></span>}{row.remote?.archived ? '已归档' : summary ?? '暂无消息'}</span>
                      {category && category !== '完成' && <span className="bc-list-task-status" role="img" aria-label={category} data-tip={category} data-task-category={category}>
                        {category === '进行中' ? <span className="bc-ring" /> : category === '失败' ? <Icon name="failure" size={12} /> : <span className="size-2 rounded-full bg-[var(--accent)]" />}
                      </span>}
                      {row.unread > 0 ? <span className="bc-unread bc-pill" data-tip={`未读 ${row.unread}`}>{row.unread}</span>
                        : !taskRow && row.running > 0 && <small className="bc-inline bc-fine" data-tip={`运行中 ${row.running}`}><Ring />{row.running}</small>}
                    </span>
                  </span>
                </button>
                {pinned && <div className="bc-pinned-rule" />}
              </div>
            }) : TODO_GROUPS.map((group) => {
              const items: (Todo & { question?: BotCollaborationQuestion })[] = [
                ...todos.filter((t) => t.group === group), ...(group === '提问' ? collaborationTodos : []),
              ]
              return items.length > 0 && <section key={group}><h3 className="bc-todo-group bc-aux">{group}</h3>
                {items.map((item) => {
                  const remote = item.remote
                  const candidate = remote?.merge_todo
                  const selected = item.question?.collaboration_id ? currentCollaboration?.locate?.id : locate?.id
                  const retry = retryInstallLabel(remote)
                  const install = installRetries[item.id]
                  const error = install?.failedRevision !== undefined && install.failedRevision === remote?.revision
                  const button = <button type="button" className="bc-row" key={item.id} data-bot-row={candidate || retry ? undefined : item.id} data-tip={item.tip} aria-current={!phone && selected === (remote?.message_id ?? item.question?.id ?? item.id)} onClick={() => void openTodo(item)}>
                    <span className="bc-avatar bc-list-size"><Icon name={item.icon} size={20} /></span><span className="bc-row-copy">
                      <strong className={retry ? 'block' : 'bc-ell block'}>{firstText(item.title)}</strong>{item.question && <CollaborationQuestionTimer question={item.question} />}
                      <small className={retry ? 'bc-aux bc-install-detail block' : 'bc-aux bc-ell block'}>{retry ? (error ? '无法重试安装，请再试一次。' : remote?.detail)
                        : <>来自 {all.find((r) => r.id === item.project)?.name ?? '主管'} · {clock(item.at, true)}</>}</small>
                    </span>
                  </button>
                  if (retry && remote) return <div key={item.id} data-bot-row={item.id} className="bc-install-todo" aria-busy={!!install?.pending}>
                    {button}
                    <button type="button" className="bc-btn bc-install-retry" disabled={!!install?.pending} onClick={(e) => {
                      e.stopPropagation(); void retryInstall(remote)
                    }}>{install?.pending ? '重试中…' : retry}</button>
                  </div>
                  return candidate && remote ? <MergeTodoRow key={item.id} todo={remote} candidate={candidate}
                    onCorrect={remote.conversation_id ? () => {
                      const id = remote.conversation_id!
                      showConversation(id)
                      setResendDraft({ id, text: `请修正任务 ${candidate.task_id} 的候选（第 ${candidate.revision} 版）未通过审查的问题。`,
                        consume: () => setResendDraft(undefined) })
                    } : undefined}
                    onDetails={(review) => reviewTodo(candidate.task_id, remote.bot_id, review)}>{button}</MergeTodoRow> : button
                })}
              </section>
            })}
            {page === 'chat' && archivedMatches.map((p) => <button type="button" key={p.id} className="bc-row" data-bot-row={p.id}
              onClick={() => setModal({ kind: 'profile', project: p.id, tab: 'bio' })}>
              <BotAvatar name={p.name} size="list-size" /><span className="bc-row-copy"><strong className="bc-ell block">{p.name}</strong><small className="bc-fine block">已归档</small></span>
            </button>)}
            {page === 'todo' && !todoCount && !collaborationTodos.length && <p className="bc-fine px-2.5 py-3">暂无待办</p>}
            {page === 'todo' && bot.todos?.next_cursor && <button type="button" className="bc-btn mx-2.5 my-2" disabled={todoLoading} onClick={() => {
              setTodoLoading(true); void botSession.todos(true).catch((e: Error) => setBotError(e.message)).finally(() => setTodoLoading(false))
            }}>加载更多待办</button>}
          </ReorderRows>
        </aside>}
        {!mobileList && <main className="bc-main" aria-label="聊天" data-page={phone ? '' : undefined}>
          {currentCollaboration && collaborationItem && (collaborationPeer || collaborationItem.legacy_thread_id) ? <CollaborationThread key={collaborationItem.id} item={collaborationItem} detail={collaborationDetail}
            owner={{ name: collaborationOwner?.name ?? botName(currentCollaboration.owner), conversationId: collaborationOwner?.id ?? '' }} peer={collaborationPeer ? botName(collaborationPeer) : undefined} bots={bot.bots} locate={currentCollaboration.locate}
            backLabel={page === 'todo' ? '返回待办' : `返回${c.name}`}
            onBack={() => {
              setCollaboration(undefined)
              if (currentCollaboration.summaryId) setLocate({ id: collaborationSummaryAnchor(currentCollaboration.summaryId), nonce: Date.now(), highlightEvent: true })
              if (page === 'todo') setPhoneList(true)
            }} onOwner={() => { if (collaborationOwner) showConversation(collaborationOwner.id) }} onStop={(id) => botSession.stopCollaboration(id)} />
          : bot.enabled && (pendingConversation || !c.remote) ? <p className="bc-fine px-4 py-3">{botError ? '无法读取会话' : '正在读取会话…'}</p>
          : selectedHelper && !bot.enabled ? <BotThread key={selectedHelper.id} task={selectedHelper} name={c.name} supervisor={supervisor}
            onBack={() => setHelper('')} onTeam={showTeam} onResult={() => showResult(selectedHelper.id)} />
          : <ChatPanel key={c.id} conversation={c} tasks={teamTasks} limit={limit} running={botTeam?.running_count} teamOpen={teamOpen} onTeam={showTeam} onBack={() => {
              if (c.remote?.parent_id) showConversation(c.remote.parent_id)
              else if (page === 'todo') setPhoneList(true)
              else showPage('chat')
            }}
            onProfile={profile} onTask={showHelper} onPlan={showPlan} onResult={showResult} onArchive={() => showPage('chat')}
            onJump={showConversation} onCollaboration={(id, owner, summaryId) => showCollaboration(id, owner, { summaryId })} onAccess={showAccess} resendDraft={resendDraft?.id === c.id ? resendDraft : undefined}
            onResend={(id, text) => { showConversation(id); setResendDraft({ id, text, consume: () => setResendDraft(undefined) }) }}
            onLocate={(id) => setLocate({ id, nonce: Date.now() })} plans={plans} todos={todos} locate={locate} focusInput={startTask}
            onApprove={async (plan, via) => {
              const result = await topicsApi.approve(plan.id, via)
              if (bot.enabled) void botSession.todos(false, true).catch((e: Error) => setBotError(e.message))
              else setPlans((list) => list.map((p) => p.id === plan.id ? result.plan : p))
            }}
            backLabel={page === 'todo' ? '返回待办' : '返回会话列表'} />}
        </main>}
        {teamOpen && <BotTeam {...teamProps} />}
      </>}
      <nav className="tabbar glass" aria-label="主导航" style={{ '--tabs': 4, '--tab-i': tabIndex } as CSSProperties}>
        <span className="tabbar-lens" aria-hidden="true" />{tabs.map(([key, icon, text]) => navButton(key, icon, text, true))}{me(true)}
      </nav>
    </div>
    {phone && mobileTeam && <BotTeam phone {...teamProps} />}
    {modal?.kind === 'new' && <ProjectEditor onClose={close} onCreated={showProjectConversation} />}
    {modal?.kind === 'profile' && <ProfileDialog key={`${modal.bot ?? modal.project}:${modal.tab}:${modal.topic ?? ''}`} bot={bot.bots[modal.bot ?? '']} project={wb.data?.projects.find((p) => p.id === modal.project)} initial={modal.tab} initialTopic={modal.topic} onClose={close} onPlan={showPlan}
      onConversation={(id) => { close(); showConversation(id) }} />}
    {modal?.kind === 'plan' && <PlanDialog key={modal.id} id={modal.id} onClose={close} />}
    {modal?.kind === 'result' && modalTask && <ResultDialog key={modal.id} task={modalTask} botId={modal.botId} initialReview={modal.review} onClose={close} />}
    {route.view === 'task' && route.id !== taskClosed && <BotDialog icon="todo" title={wb.data?.tasks.find((t) => t.id === route.id)?.title ?? '任务'} size="detail" onClose={() => setTaskClosed(route.id)}>
      <div className="bc-body"><Suspense fallback={null}><TaskView id={route.id} /></Suspense></div>
    </BotDialog>}
    {state.runSheet && <RunSheet id={state.runSheet} onClose={() => { ui.state.runSheet = ''; ui.emit() }} />}
    {state.notesOpen && <Suspense fallback={null}><NotesDialog onMessage={showConversation} /></Suspense>}
    {state.settings && <Suspense fallback={null}><SettingsModal onLogout={onLogout} /></Suspense>}
    {(botError || (wb.error && !wb.data)) && <p className="fixed bottom-4 left-1/2 -translate-x-1/2 bc-card p-3 z-40" role="alert">{botError || wb.error}</p>}
  </RetryReviewScope>
}
