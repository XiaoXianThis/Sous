import { confirmAction } from './ConfirmAction'
import { useEffect, useId, useRef, useState, type ReactNode } from 'react'
import { api, ApiError } from '../lib/api'
import type { Bot, BotPermissions } from '../lib/bot-api'
import { botSession, useBotSession } from '../lib/bot-session'
import { loadOverview, onHubEvent, useWb } from '../lib/app'
import { autoFile, type AutoFile } from '../lib/auto-work'
import { actionsFor, actionError, actOnHelper, helperApi, helperStateText, mergeStateStatus, refreshHelper, type HelperAction, type HelperTask, type MergeReviewRefresh } from '../lib/helper-tasks'
import { mergeReason } from '../lib/bot-work-view'
import { isArchived, locationsOf } from '../lib/workbench'
import { setArchived } from '../lib/projects'
import { modeText } from '../lib/tasks'
import { diffLines } from '../lib/bot-result'
import type { Project } from '../lib/types'
import { useAutoWork } from './AutoWorkResult'
import BotMemories from './BotMemories'
import { IconButton } from './BotParts'
import Icon from './Icon'
import Memories from './Memories'
import Locations from './Locations'
import PlanDoc from './PlanDoc'
import { topicsApi, touchesTopics } from '../lib/topics-plans'
import ProjectTopics from './ProjectTopics'
import { Dialog, DialogContent, DialogTitle, useDialogDismiss } from './ui/dialog'
import RetryReviewAction, { useCandidateMutation, useReviewRetryRequested } from './RetryReviewAction'
import { SheetPageContext } from './Sheet'

export function BotDialog({ icon, title, size, tabs, children, foot, onClose }: {
  icon: string; title: string; size?: 'detail' | 'profile'; tabs?: ReactNode; children: ReactNode; foot?: ReactNode; onClose: () => void
}) {
  return <Dialog open onOpenChange={(o) => !o && onClose()}>
    <DialogContent animatePanel overlay="backdrop bc-scrim" className={`bc-dialog ${size ? `bc-${size}` : ''}`}>
      <header className="bc-bar"><Icon name={icon} size={16} /><DialogTitle className="bc-grow bc-ell">{title}</DialogTitle>{tabs}
        <BotDialogClose />
      </header>
      {children}{foot && <footer className="bc-foot">{foot}</footer>}
    </DialogContent>
  </Dialog>
}

function BotDialogClose() {
  const dismiss = useDialogDismiss()
  return <IconButton icon="x" label="关闭" data-back onClick={dismiss} />
}

const pages = [ ['bio', '资料', 'user'], ['perms', '权限', 'shield'], ['topics', '话题与方案', 'plan'], ['signals', '线索', 'inbox'], ['memory', '记忆', 'brain'] ] as const
export type ProfileTab = (typeof pages)[number][0]

export function ProfileDialog({ project, bot, initial, initialTopic = '', onClose, onPlan, onConversation }: {
  project?: Project; bot?: Bot; initial: ProfileTab; initialTopic?: string; onClose: () => void; onPlan: (id: string) => void; onConversation?: (id: string) => void
}) {
  const [tab, setTab] = useState<ProfileTab>(initial)
  const [section, setSection] = useState<'topics' | 'plans'>('topics')
  const [topic, setTopic] = useState(initialTopic)
  const botState = useBotSession()
  const [name, setName] = useState(bot?.name ?? project?.name ?? '主管')
  const [avatar, setAvatar] = useState(bot?.avatar.kind === 'initial' ? bot.avatar.value : '')
  const [version] = useState(bot?.profile_version)
  const [repo, setRepo] = useState(project?.repo_url ?? '')
  const [notes, setNotes] = useState(bot?.persona ?? project?.notes ?? '')
  const [mode, setMode] = useState(project?.default_mode ?? '')
  const [persona, setPersona] = useState(project?.default_persona ?? '')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const data = useWb().data
  const locations = project ? locationsOf(project, new Map(data?.nodes.map((n) => [n.id, n]))) : []
  const botId = bot?.id
  const botMain = botState.conversations.find((row) => row.bot_id === botId)?.id
  const editable = bot ? tab === 'bio' && !bot.archived_at : !!project && (tab === 'bio' || tab === 'perms')
  const permissionEditor = useBotPermissionEditor(botId, botId ? botState.permissions[botId] : undefined)
  useEffect(() => {
    if (!botId) return
    let live = true
    const load = tab === 'perms' ? botSession.permissions(botId) : tab === 'topics' && botMain ? botSession.detail(botMain) : undefined
    void load?.catch((e: Error) => { if (live) setError(e.message) })
    return () => { live = false }
  }, [botId, botMain, tab])
  async function save() {
    if (!editable) return
    setError(''); setBusy(true)
    try {
      if (bot && version !== undefined) {
        const changes = {
          ...(name !== bot.name ? { name } : {}), ...(notes !== bot.persona ? { persona: notes } : {}),
          ...(bot.avatar.kind === 'initial' && avatar.trim() && avatar !== bot.avatar.value ? { avatar: { kind: 'initial' as const, value: avatar } } : {}),
        }
        if (Object.keys(changes).length) await botSession.saveProfile(bot.id, { profile_version: version, ...changes })
        if (project && repo !== project.repo_url && (repo || project.repo_url)) await api.updateProject(project.id, { repo_url: repo })
      } else if (project) {
        await api.updateProject(project.id, tab === 'bio' ? { name, notes, repo_url: repo } : { default_mode: mode, default_persona: persona })
      }
      await loadOverview(); onClose()
    } catch (e) { setError((e as Error).message) }
    finally { setBusy(false) }
  }
  async function archive() {
    if (!project) return
    setBusy(true); setError('')
    try { await setArchived(project, !isArchived(project)); onClose() }
    catch (e) { setError((e as Error).message) }
    finally { setBusy(false) }
  }
  const tabs = (visibility: string) => <div className={`bc-segmented bc-profile-tabs ${visibility}`} role="group" aria-label="资料页签">
    {pages.map(([key, label, icon]) => <button key={key} type="button" aria-pressed={key === tab} onClick={() => { setTab(key); setError('') }}><Icon name={icon} size={14} />{label}</button>)}
  </div>
  const canArchive = !!project && tab === 'bio'
  return <BotDialog icon="info" title={bot?.name ?? project?.name ?? '主管'} size="profile" onClose={onClose} tabs={tabs('bc-desktop-only')}
    foot={tab === 'perms' && bot ? (permissionEditor.editable || permissionEditor.note) && <>
      {permissionEditor.note && <small className="bc-fine" role="status">{permissionEditor.note}</small>}
      {permissionEditor.editable && <button className="bc-btn bc-primary ml-auto" type="button" disabled={!permissionEditor.dirty || permissionEditor.busy} onClick={() => void permissionEditor.save()}>保存</button>}
    </> : editable || canArchive ? <>{canArchive && <button type="button" className="bc-btn" onClick={() => void archive()} disabled={busy}>{project && isArchived(project) ? '激活' : '归档'}</button>}
      {editable && <button className="bc-btn bc-primary ml-auto" type="submit" form="bot-profile" disabled={busy || !name.trim()}>保存</button>}</> : undefined}>
    {tabs('bc-phone-only')}
    <div className="bc-body">
      {tab === 'bio' && <form id="bot-profile" className="bc-form-grid" onSubmit={(e) => { e.preventDefault(); void save() }}>
        <label>名字<input className="bc-field" value={name} required readOnly={!editable} maxLength={bot ? 100 : undefined} onChange={(e) => setName(e.target.value)} /></label>
        <label>头像<input className="bc-field" readOnly={!editable || bot?.avatar.kind !== 'initial'} maxLength={bot ? 2 : undefined}
          value={bot ? bot.avatar.kind === 'initial' ? avatar : bot.avatar.kind === 'image' ? '图片头像' : '图案头像' : project ? Array.from(name.trim())[0] ?? '' : 'S'} onChange={(e) => setAvatar(e.target.value)} /></label>
        <label>人格与职责<textarea className="bc-field" value={bot || project ? notes : '跨项目协调，派活和移交。'} readOnly={!editable} maxLength={bot ? 2000 : undefined} onChange={(e) => setNotes(e.target.value)} /></label>
        {project && <><label>仓库地址<input className="bc-field" value={repo} readOnly={!editable} onChange={(e) => setRepo(e.target.value)} /></label>
          {locations.length > 0 && <Locations locations={locations} />}</>}
      </form>}
      {tab === 'perms' && bot && <BotPermissionFields value={permissionEditor.value} projects={data?.projects ?? []} autoMerge={permissionEditor.autoMerge}
        onAutoMergeChange={permissionEditor.editable ? permissionEditor.change : undefined} busy={permissionEditor.busy} />}
      {tab === 'perms' && !bot && <form id="bot-profile" className="bc-form-grid" onSubmit={(e) => { e.preventDefault(); void save() }}>
        <dl className="bc-form-readonly"><dt>项目范围</dt><dd>{project?.name ?? '所有项目'}</dd></dl>
        {project ? <>
          <label>默认预设<select className="bc-field" value={persona} onChange={(e) => setPersona(e.target.value)}><option value="">不指定</option>{(data?.personas ?? []).map((p) => <option key={p.id} value={p.id}>{p.name}</option>)}</select></label>
          <label>权限模式<select className="bc-field" value={mode} onChange={(e) => setMode(e.target.value as Project['default_mode'])}><option value="">按全局默认</option>{Object.entries(modeText).map(([k, v]) => <option key={k} value={k}>{v}</option>)}</select></label>
        </> : null}
        <p className="bc-fine">暂无独立的 bot 权限设置</p>
      </form>}
      {tab === 'topics' && (project ? <>
        <div className="bc-segmented mb-3" role="group" aria-label="话题与方案">
          <button aria-pressed={section === 'topics'} onClick={() => setSection('topics')}>话题</button>
          <button aria-pressed={section === 'plans'} onClick={() => setSection('plans')}>方案</button>
        </div>
        <ProjectTopics project={project.id} section={section} topicId={topic} planId="" onTopic={(id) => { setTopic(id); setSection('topics') }} onPlan={onPlan}
          botThread={bot ? { find: (id) => botState.details[botMain ?? '']?.children.find((c) => c.kind === 'topic' && c.subject_id === id)?.id, open: onConversation } : undefined}
          onSection={(next) => { if (next === 'inbox') setTab('signals'); else setSection(next) }} />
      </> : <p className="bc-fine">暂无话题与方案</p>)}
      {tab === 'signals' && (project ? <ProjectTopics project={project.id} section="inbox" topicId="" planId="" onTopic={(id) => { setTopic(id); setSection('topics'); setTab('topics') }} onPlan={onPlan} onSection={() => setTab('topics')} /> : <p className="bc-fine">暂无线索</p>)}
      {tab === 'memory' && (bot ? <BotMemories key={`${bot.id}:${bot.perm_version}`} id={bot.id} projects={data?.projects ?? []} /> : project ? <p className="bc-fine">暂无项目记忆</p> : <SheetPageContext.Provider value={true}><div className="embed"><Memories onClose={onClose} /></div></SheetPageContext.Provider>)}
      {error && <p className="bc-fine" role="alert">{error}</p>}
    </div>
  </BotDialog>
}

const toolLabels = new Map(Object.entries({
  send: '发消息', ask: '提问', reply: '回复', thread_read: '读线程', thread_search: '搜线程', stay_silent: '不回复',
  current_time: '查时间', project_list: '项目列表', topic_list: '话题列表', topic_get: '读话题', topic_create: '建话题',
  topic_update: '改话题', topic_link: '关联话题', topic_close: '关话题', topic_post: '话题发言', plan_get: '读方案',
  plan_draft: '起草方案', plan_revise: '改方案', plan_submit: '提交方案', memory_search: '搜记忆', memory_save: '记下',
  memory_forget: '忘掉', inbox_list: '看收件箱', signal_triage: '分拣线索', handoff: '移交', delegate: '委派',
  steer: '插话', stop: '叫停', order_delivery: '排合并顺序',
}))

function useBotPermissionEditor(botId: string | undefined, snapshot: BotPermissions | undefined) {
  const [draft, setDraft] = useState<{ base: BotPermissions; autoMerge: boolean }>()
  const [notice, setNotice] = useState('')
  const [changedElsewhere, setChangedElsewhere] = useState(false)
  const [busy, setBusy] = useState(false)
  const saving = useRef(false)
  const value = draft?.base ?? snapshot
  const editable = !!value && typeof value.requested.auto_merge === 'boolean' && !value.unsupported.includes('auto_merge')
  const dirty = !!draft

  useEffect(() => onHubEvent((ev) => {
    if (draft && ev.type === 'bot.changed' && ev.payload?.bot_id === botId && ev.payload.reason === 'permissions') setChangedElsewhere(true)
  }), [botId, draft])

  function change(autoMerge: boolean) {
    if (!value || !editable || saving.current) return
    // Keep the edited version even if a notification refreshes the shared snapshot.
    const next = autoMerge === value.requested.auto_merge ? undefined : { base: value, autoMerge }
    setDraft(next); setNotice('')
    if (!next) setChangedElsewhere(false)
  }

  async function save() {
    if (!botId || !draft || !editable || saving.current) return
    saving.current = true
    setNotice(''); setBusy(true)
    try {
      await botSession.savePermissions(botId, draft.base.version, draft.autoMerge)
      setDraft(undefined); setChangedElsewhere(false)
    } catch (e) {
      if (e instanceof ApiError && e.status === 409 && e.code === 'stale_version') {
        try {
          await botSession.permissions(botId, true)
          setDraft(undefined); setChangedElsewhere(false)
          setNotice('权限刚被改过，已刷新，请重新确认')
        } catch (refreshError) { setNotice(`没保存上：${(refreshError as Error).message}`) }
      } else setNotice(`没保存上：${(e as Error).message}`)
    } finally { saving.current = false; setBusy(false) }
  }

  return { value, editable, dirty, busy, autoMerge: draft?.autoMerge, change, save,
    note: notice || (changedElsewhere ? '权限在别处改过，保存时会重新确认' : '') }
}

export function BotPermissionFields({ value, projects, autoMerge, onAutoMergeChange, busy }: {
  value?: BotPermissions; projects: Project[]; autoMerge?: boolean; onAutoMergeChange?: (checked: boolean) => void; busy?: boolean
}) {
  const switchId = useId()
  const helpId = `${switchId}-help`
  if (!value) return <p className="bc-fine">正在读取权限…</p>
  const p = value.effective
  const requested = value.requested.auto_merge
  const limited = requested === true && p.auto_merge === false
  const help = limited ? '已打开，但项目规则现在不允许自动合并' : '检查通过后直接合并到主干，不再等你确认'
  const budget = !p.budget ? '不限' : /^(day|daily)$/i.test(p.budget.window) && /^calls?$/i.test(p.budget.unit)
    ? `每天 ${p.budget.limit} 次调用` : `${p.budget.window}：${p.budget.limit} ${p.budget.unit}`
  const field = (label: string, content?: ReactNode) => <div className="bc-form-readonly">
    <dt>{label}</dt><dd>{content || <span className="bc-readonly-empty">无</span>}</dd>
  </div>
  return <div className="bc-form-grid">
    <dl className="bc-form-grid">
      {field('项目范围', p.project_ids.map((id) => projects.find((item) => item.id === id)?.name ?? id).join('、'))}
      {field('并行上限', String(p.max_parallel))}
      {field('可用助手', p.helpers.join('、'))}
      {field('额度池', p.pool_ids.join('、'))}
      {field('工具', p.tools.length > 0 && <ul className="bc-permission-tools">{p.tools.map((tool) => <li key={tool} className="bc-pill bc-ell" data-tip={tool}>{toolLabels.get(tool) ?? tool}</li>)}</ul>)}
      {field('预算', budget)}
      {field('联网限制', p.network === 'off' ? '关' : '按配置限制')}
      {!onAutoMergeChange && field('自动合并', requested === true ? '开' : requested === false ? '关' : undefined)}
    </dl>
    {onAutoMergeChange ? <div className="bc-permission-switch">
      <label htmlFor={switchId}>自动合并</label>
      <div className="bc-permission-switch-row">
        <input id={switchId} type="checkbox" role="switch" className="bc-switch" checked={autoMerge ?? requested} disabled={busy}
          aria-describedby={helpId} onChange={(e) => onAutoMergeChange(e.target.checked)} />
        <p id={helpId} className="bc-aux">{help}</p>
      </div>
    </div> : <>
      {limited && <p className="bc-aux">{help}</p>}
      <p className="bc-fine">当前权限只读</p>
    </>}
  </div>
}

export function PlanDialog({ id, onClose }: { id: string; onClose: () => void }) {
  const [version, setVersion] = useState(id)
  const [rev, setRev] = useState(0)
  const [title, setTitle] = useState('')
  useEffect(() => onHubEvent((ev) => { if (touchesTopics(ev.type)) setRev((n) => n + 1) }), [])
  useEffect(() => {
    let alive = true
    void topicsApi.plan(version).then(({ plan }) => { if (alive) setTitle(plan.title) }, () => {})
    return () => { alive = false }
  }, [version])
  return <BotDialog icon="plan" title={title || '方案'} size="detail" onClose={onClose}>
    <div className="bc-body"><PlanDoc key={version} id={version} rev={rev} onOpenVersion={setVersion} /></div>
  </BotDialog>
}

type MergeFeedback =
  | { kind: 'idle' }
  | { kind: 'queued' }
  | { kind: 'stale' }
  | { kind: 'error'; message: string }

function ConflictTasks({ task }: { task: HelperTask }) {
  const linkedId = task.follows ?? task.merge?.continuation_task_id
  const [linked, setLinked] = useState<HelperTask>()
  useEffect(() => {
    if (!linkedId) return
    let live = true
    void helperApi.get(linkedId).then((details) => { if (live) setLinked(details) }, () => { if (live) setLinked(undefined) })
    return () => { live = false }
  }, [linkedId, task.updated_at])
  if (!linkedId) return null
  const related = linked?.id === linkedId ? linked : undefined
  const original = task.follows ? related : task
  const continuation = task.follows ? task : related
  const candidate = original?.merge
  return <section className="bc-fine shrink-0 break-words px-4 py-2" aria-label="冲突处理关联任务">
    <p>原任务：{original?.title ? `${original.title} · ` : ''}<span className="bc-mono selectable">{original?.id ?? linkedId}</span></p>
    <p>跟进任务：{continuation?.title ? `${continuation.title} · ` : ''}<span className="bc-mono selectable">{continuation?.id ?? linkedId}</span></p>
    {candidate && <p>原候选：第 {candidate.candidate_rev} 版{candidate.branch_ref && <> · <bdi className="bc-mono selectable">{candidate.branch_ref}</bdi></>}
      {candidate.state === 'superseded' && ' · 已被取代'}</p>}
  </section>
}

export function ResultDialog({ task: liveTask, botId, initialReview, onClose }: { task: HelperTask; botId?: string; initialReview?: boolean; onClose: () => void }) {
  // This dialog is the confirmation. A new store snapshot is not a new preview.
  const [preview] = useState(liveTask)
  const approval = preview.merge?.approval
  const approvalVersion = approval?.approval_version
  const hasVersion = typeof approvalVersion === 'string' && approvalVersion.length > 0
  const [mergeFeedback, setMergeFeedback] = useState<MergeFeedback>(() => approval && !hasVersion ? { kind: 'stale' } : { kind: 'idle' })
  const submitted = mergeFeedback.kind === 'queued'
  const task = approval && !submitted ? preview : liveTask
  const bots = useBotSession()
  const botChat = bots.enabled
  const reviewTitle = bots.todos?.todos.find((todo) => todo.kind === 'blocked_change' && todo.source_id === task.id && todo.reason_code === 'needs_review')?.title
  const [missingProjection, setMissingProjection] = useState(false)
  const p3 = !!preview.merge || !!liveTask.merge || missingProjection
  const merge = missingProjection ? undefined : task.merge
  const failedReview = bots.todos?.todos.find((todo) => todo.kind === 'blocked_change' &&
    todo.merge_todo?.task_id === task.id && todo.merge_todo.reason === 'review_failed')?.merge_todo
  const reviewFailed = !!failedReview || merge?.blocked_code === 'review_failed' ||
    (liveTask.merge?.candidate_rev === merge?.candidate_rev && liveTask.merge?.blocked_code === 'review_failed')
  const reviewRetryRequested = useReviewRetryRequested(task.id)
  const approvalTodo = reviewRetryRequested ? bots.todos?.todos.find((todo) => todo.kind === 'blocked_change' &&
    todo.merge_todo?.task_id === task.id && todo.merge_todo.reason === 'needs_review' && todo.merge_todo.approval)?.merge_todo : undefined
  const returnedApproval = approvalTodo?.approval_pin
  const sameApproval = returnedApproval && merge?.approval &&
    (['approval_version', 'candidate_rev', 'candidate_oid', 'candidate_tree_oid', 'target_oid', 'manifest_digest'] as const)
      .every(key => returnedApproval[key] === merge.approval?.[key])
  const waitingForReview = reviewRetryRequested && !reviewFailed && (merge?.state === 'queued' || merge?.state === 'reviewing')
  const pin = approvalVersion
  const previewRevision = `${task.updated_at}:${task.merge?.candidate_rev ?? ''}:${pin ?? ''}`
  const { work } = useAutoWork(task.id, true, previewRevision)
  const files = work?.changes ?? []
  const [selected, setSelected] = useState(0)
  const [tab, setTab] = useState<'files' | 'review'>(initialReview ? 'review' : 'files')
  const [file, setFile] = useState<AutoFile | null>(null)
  const [fileError, setFileError] = useState('')
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const available = files[selected]?.path
  useEffect(() => {
    setFile(null); setFileError('')
    if (!available) return
    let alive = true
    void autoFile(task.id, selected).then((v) => { if (alive) setFile(v) }, (e: Error) => { if (alive) setFileError(e.message) })
    return () => { alive = false }
  }, [task.id, selected, available, previewRevision])
  useEffect(() => {
    if (!botChat || !p3) return
    let live = true
    const unsubscribe = onHubEvent((ev) => {
      const change = ev.payload
      if (!change) return
      const teamChanged = ev.type === 'bot.team.changed' && (change.task_id ? change.task_id === task.id : !!botId && change.bot_id === botId)
      const todoChanged = ev.type === 'bot.todo.changed' && change.kind === 'blocked_change' && change.source_id === task.id
      if (!teamChanged && !todoChanged) return
      void refreshHelper(task.id).then(() => { if (live) setMissingProjection(false) }, () => { if (live) setMissingProjection(true) })
    })
    return () => { live = false; unsubscribe() }
  }, [botChat, p3, botId, task.id])
  const project = useWb().data?.projects.find((p) => p.id === task.project_id)
  async function act(action: HelperAction) {
    setBusy(true); setError('')
    try { await actOnHelper(task.id, action) }
    catch (e) { setError(actionError(e, action)) }
    finally { setBusy(false) }
  }
  const liveMerge = missingProjection ? undefined : liveTask.merge
  const reviewRefresh = liveMerge?.review_refresh
  const refreshPhase = liveMerge?.review_refresh_pending
  const refreshStatus = refreshPhase === 'queued' ? '已排队重新审查' : refreshPhase === 'reviewing' ? '正在重新审查' : undefined
  const [observedRefresh, setObservedRefresh] = useState(false)
  // Once authority shows a refresh, this preview cannot become an approval again.
  if ((reviewRefresh || refreshPhase) && !observedRefresh) setObservedRefresh(true)
  const [invalidRefresh, setInvalidRefresh] = useState<MergeReviewRefresh>()
  const [submittingReview, setSubmittingReview] = useState(false)
  const [reviewError, setReviewError] = useState('')
  const verificationUnproven = liveMerge?.blocked_code === 'verify_unproven'
  const canRefreshReview = !!reviewRefresh && !refreshPhase && !liveMerge?.approval && !verificationUnproven && !(invalidRefresh &&
    invalidRefresh.candidate_rev === reviewRefresh.candidate_rev && invalidRefresh.manifest_digest === reviewRefresh.manifest_digest &&
    invalidRefresh.invalidation_generation === reviewRefresh.invalidation_generation)
  const mutation = useCandidateMutation(task.id, reviewRefresh?.candidate_rev ?? approval?.candidate_rev ?? merge?.candidate_rev ?? 0)
  const committing = useRef(false)
  const stale = mergeFeedback.kind === 'stale'
  useEffect(() => {
    if (!stale) return
    void refreshHelper(task.id).catch(() => {})
  }, [stale, task.id])
  const refreshing = observedRefresh || !!reviewRefresh || !!refreshPhase
  const queued = submitted && !refreshing && merge?.approval?.approval_version === approvalVersion
  const canApprove = !!approval && hasVersion && !stale && !submitted && !missingProjection && !refreshing && !verificationUnproven && !reviewFailed && (!reviewRetryRequested || !!sameApproval)
  async function approveMerge() {
    if (!canApprove || !approval || !hasVersion || committing.current) return
    const release = mutation.acquire()
    if (!release) return
    committing.current = true
    setBusy(true)
    try {
      // Recent-auth may retry the same body, but a conflict never does.
      await helperApi.approveMerge(task.id, { ...approval, approval_version: approvalVersion })
      setMergeFeedback({ kind: 'queued' })
    } catch (e) {
      setMergeFeedback(e instanceof ApiError && e.status === 409
        ? { kind: 'stale' }
        : { kind: 'error', message: (e as Error).message })
    } finally {
      try { if (botChat) await botSession.todos(false, true).catch(() => {}) }
      finally { release(); committing.current = false; setBusy(false) }
    }
  }
  async function refreshReview() {
    if (!canRefreshReview || !reviewRefresh) return
    const release = mutation.acquire()
    if (!release) return
    setSubmittingReview(true); setReviewError('')
    try {
      try {
        await helperApi.refreshReview(task.id, reviewRefresh)
      } catch (e) {
        if (!(e instanceof ApiError) || e.status !== 409) {
          setReviewError((e as Error).message || '操作未完成，请重试。')
        } else setReviewError(e.code === 'verify_unproven' ? mergeReason('verify_unproven') : '审批信息已更新，请重新查看并确认。')
      }
      // Accepted is not an authoritative queue state. Hide this pin and reread.
      setInvalidRefresh(reviewRefresh); setSubmittingReview(false)
      const [detail] = await Promise.allSettled([
        refreshHelper(task.id), botChat ? botSession.todos(false, true) : Promise.resolve(),
      ])
      setMissingProjection(detail.status === 'rejected')
    } finally {
      release(); setSubmittingReview(false)
    }
  }
  const statusMerge = refreshing ? liveMerge : merge
  const stateStatus = statusMerge && !canApprove && !queued
    ? refreshing && !statusMerge.blocked_code ? undefined : mergeStateStatus(statusMerge)
    : undefined
  const mergeStatus = stale || (!canApprove && !queued && !!liveMerge?.approval) ? '审批信息已更新，请重新查看并确认。'
    : queued ? '已确认 · 排队合并'
    : mergeFeedback.kind === 'error' ? `没合上：${mergeFeedback.message}`
    : canApprove ? '审查已通过，等你确认合并'
    : statusMerge?.blocked_code === 'needs_review' ? reviewTitle || stateStatus?.text : stateStatus?.text
  const actions = actionsFor(task)
  const previewable = file && !file.before.binary && !file.after.binary
  const transcript = task.transcript_tail?.trim() ? <details className="bc-tool-fold bc-run-log bc-fine ml-0">
    <summary>执行过程</summary><pre className="bc-mono whitespace-pre-wrap break-all selectable">{task.transcript_tail}</pre>
  </details> : null
  return <BotDialog icon="report" title={task.title} size="detail" onClose={onClose}
    tabs={<div className="bc-segmented bc-detail-tab" role="group" aria-label="成果详情">
      <IconButton icon="file" label="文件" aria-pressed={tab === 'files'} onClick={() => setTab('files')} />
      <IconButton icon="shield" label="审查" aria-pressed={tab === 'review'} onClick={() => setTab('review')} />
    </div>}
    foot={p3 || reviewFailed ? <><small className="bc-fine" role="status" data-tip={stateStatus?.tip}>{submittingReview ? '正在提交…' : reviewError || refreshStatus || (canRefreshReview ? '审查通过后，仍需你确认合并。' : reviewFailed ? '审查未通过' : waitingForReview ? '等待审查' : mergeStatus)}</small>
      {failedReview && <div className="flex flex-wrap gap-1 justify-end"><RetryReviewAction candidate={failedReview} /></div>}
      {(canRefreshReview || submittingReview) && <button type="button" className="bc-btn bc-primary" disabled={mutation.inFlight || submittingReview}
        onClick={() => void refreshReview()}>按新规则重新审查</button>}
      {(canApprove || queued) && !submittingReview && <div className="flex shrink-0 gap-1 justify-end">
        {canApprove && <button type="button" className="bc-btn" disabled={busy} onClick={onClose}>稍后</button>}
        <button type="button" className="bc-btn bc-primary" disabled={busy || queued || mutation.inFlight} onClick={() => void approveMerge()}>{queued ? '已排队' : reviewRetryRequested ? '确认合并' : '合并'}</button>
      </div>}
    </> : <><small className="bc-fine">{helperStateText(task.state)}{task.branch && ` · ${task.branch}`}</small><div className="flex flex-wrap gap-1 justify-end">
      {actions.includes('undo') && !project?.repo_url && !task.branch && <button className="bc-btn" disabled={busy} onClick={() => confirmAction('撤销合并？', '撤销后项目里的文件会恢复成合并前的样子。', '撤销合并', () => actOnHelper(task.id, 'undo'))}>撤销合并</button>}
      {botChat && actions.includes('confirm') && <button className="bc-btn bc-primary" disabled={busy} onClick={() => void act('confirm')}>确认开始</button>}
      {actions.includes('discard') && <button className="bc-btn" disabled={busy} onClick={() => confirmAction('丢弃这次成果？', '丢弃后这次成果就没有了。', '丢弃', () => actOnHelper(task.id, 'discard'))}>丢弃</button>}
      {actions.includes('merge') && <button className="bc-btn bc-primary" disabled={busy} onClick={() => void act('merge')}>合并到项目</button>}
    </div></>}>
    <ConflictTasks task={task} />
    {tab === 'files' && files.length > 0 ? <div className="bc-body bc-result-body bc-split">
      <nav className="bc-file-list bc-scroll" aria-label="改动文件">{files.map(({ path }, index) => {
        const slash = path.lastIndexOf('/') + 1
        return <button type="button" key={path} aria-current={selected === index} aria-label={path} data-tip={path} onClick={() => setSelected(index)}>
          <Icon name="file" size={12} /><span className="bc-file-name bc-ell">{path.slice(slash)}</span><small className="bc-fine bc-ell">{path.slice(0, slash)}</small>
        </button>
      })}</nav>
      <section className="bc-diff bc-scroll" aria-label="改动对比">
        {fileError ? <p className="bc-fine" role="alert">{fileError}</p> : !file ? <p className="bc-fine">正在读取文件…</p> : <>
          <p className="bc-mono">{file.path}</p>
          {!previewable ? <p className="bc-fine">此文件无法预览</p> : <>
            {(file.before.truncated || file.after.truncated) && <p className="bc-fine">预览已截断</p>}
            <pre className="bc-diff-lines bc-mono">{diffLines(file.before.text ?? '', file.after.text ?? '').map(([kind, text], i) =>
              <span key={i} className={`bc-${kind}`}>{kind === 'added' ? '+ ' : kind === 'removed' ? '− ' : '  '}{text}</span>)}</pre>
          </>}
        </>}
        {transcript}
      </section>
    </div> : <div className="bc-body bc-result-body bc-plan-text">
      {tab === 'files' && <p className="bc-fine">暂无改动文件</p>}
      {transcript}
      {work?.reason && <p>{work.reason}</p>}
      {tab === 'review' && work?.verify_exit !== undefined && <p>验证退出码：{work.verify_exit}</p>}
    </div>}
    {error && <p className="bc-fine px-4 py-2" role="alert">{error}</p>}
  </BotDialog>
}
