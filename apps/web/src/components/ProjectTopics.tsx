// The project page's 话题 / 方案 / 收件箱 tabs (topics-and-plans §6.1).
import { useEffect, useRef, useState, type DragEvent } from 'react'
import { api } from '../lib/api'
import { loadThread, onHubEvent } from '../lib/app'
import { helperStateText } from '../lib/helper-tasks'
import type { ProjectSection } from '../lib/project-focus'
import {
  closeReasonText, groupText, groupTopics, planStatusText, restorable, signalStatusText, splitSignals, topicStatus, topicsApi, touchesTopics,
  taskKindText, type Plan, type ProjectTopic, type Signal, type SignalStatus,
} from '../lib/topics-plans'
import type { Thread } from '../lib/types'
import ChatView from './ChatView'
import Icon from './Icon'
import PlanDoc from './PlanDoc'

/** Re-runs load when topics, plans, signals or tasks change on the Hub (debounced). */
function useTopicsRev(): number {
  const [rev, setRev] = useState(0)
  useEffect(() => {
    let t: ReturnType<typeof setTimeout> | undefined
    const off = onHubEvent((ev) => {
      if (!touchesTopics(ev.type)) return
      clearTimeout(t)
      t = setTimeout(() => setRev((n) => n + 1), 300)
    })
    return () => { off(); clearTimeout(t) }
  }, [])
  return rev
}

function useLoad<T>(load: () => Promise<T>, deps: unknown[]): { data: T | null; error: string; reload: () => void } {
  const [data, setData] = useState<T | null>(null)
  const [error, setError] = useState('')
  const [n, setN] = useState(0)
  useEffect(() => {
    let alive = true
    load().then((d) => { if (alive) { setData(d); setError('') } }).catch((e: Error) => { if (alive) setError(e.message) })
    return () => { alive = false }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [...deps, n])
  return { data, error, reload: () => setN((x) => x + 1) }
}

type BotTopicThread = { find: (topic: string) => string | undefined; open?: (id: string) => void }

export default function ProjectTopics({ project, section, topicId, planId, onTopic, onPlan, onSection, botThread }: {
  project: string
  section: ProjectSection
  topicId: string
  planId: string
  onTopic: (id: string) => void
  onPlan: (id: string) => void
  onSection: (s: ProjectSection) => void
  botThread?: BotTopicThread
}) {
  const rev = useTopicsRev()
  if (section === 'inbox') return <InboxPane project={project} rev={rev} onTopic={(id) => { onSection('topics'); onTopic(id) }} />
  if (section === 'plans') return <PlansPane project={project} rev={rev} planId={planId} onPlan={onPlan} />
  return <TopicsPane project={project} rev={rev} topicId={topicId} onTopic={onTopic} onPlan={(id) => { onSection('plans'); onPlan(id) }} botThread={botThread} />
}

const pane = 'grid grid-cols-[320px_minmax(0,1fr)] min-h-0 h-full border-t border-line max-[760px]:grid-cols-1'
const listCol = 'overflow-y-auto p-2.5 border-r border-line min-h-0 grid gap-2 content-start max-[760px]:border-r-0'
const field = 'w-full rounded-[12px] border border-line bg-panel px-3 py-2 text-[14px]'

export function TopicList({ topics, selected, onTopic }: { topics: ProjectTopic[]; selected: string; onTopic: (id: string) => void }) {
  const groups = groupTopics(topics)
  if (!groups.length) return <p className="m-0 p-3 text-[13px] text-muted">还没有话题。往收件箱里放些反馈，或者在下面新建一个。</p>
  return (
    <>
      {groups.map((g) => (
        <section key={g.group} className="grid gap-1" aria-label={groupText[g.group]} data-group={g.group}>
          <h3 className="m-0 px-2 pt-1 text-[12px] font-semibold text-muted">{groupText[g.group]} <span className="tabular-nums text-faint">{g.topics.length}</span></h3>
          {g.topics.map((t) => (
            <button key={t.id} className={`grid gap-0.5 text-left rounded-[12px] px-3 py-2 min-h-[56px] border-0 ${t.id === selected ? 'bg-panel shadow-soft' : 'bg-transparent hover:bg-hover'}`} onClick={() => onTopic(t.id)} aria-current={t.id === selected}>
              <span className="text-[14px] font-medium overflow-hidden text-ellipsis whitespace-nowrap">{t.title}</span>
              <span className="text-[12px] text-muted overflow-hidden text-ellipsis whitespace-nowrap">
                {g.group === 'needs_you' && t.plans.some((p) => p.status === 'pending') ? `方案待确认：${t.plans.find((p) => p.status === 'pending')!.title}` : topicStatus(t)}
              </span>
              {t.board.conclusion && <span className="text-[12px] text-faint overflow-hidden text-ellipsis whitespace-nowrap">{t.board.conclusion}</span>}
            </button>
          ))}
        </section>
      ))}
    </>
  )
}

function TopicsPane({ project, rev, topicId, onTopic, onPlan, botThread }: { project: string; rev: number; topicId: string; onTopic: (id: string) => void; onPlan: (id: string) => void; botThread?: BotTopicThread }) {
  const { data, error, reload } = useLoad(() => topicsApi.topics(project), [project, rev])
  const [title, setTitle] = useState('')
  const [adding, setAdding] = useState(false)
  const topics = data?.topics ?? []
  const shown = topicId || topics.find((t) => t.group === 'needs_you' || t.group === 'discussing')?.id || ''
  const create = async () => {
    if (!title.trim()) return
    const { topic } = await topicsApi.createTopic(project, title.trim())
    setTitle('')
    setAdding(false)
    reload()
    onTopic(topic.id)
  }
  return (
    <div className={pane}>
      <div className={`${listCol} ${topicId ? 'max-[760px]:hidden' : ''}`} aria-label="话题">
        {error && <p role="alert" className="m-0 text-[13px] text-muted">{error}</p>}
        <TopicList topics={topics} selected={shown} onTopic={onTopic} />
        {adding ? (
          <form className="grid gap-1.5" onSubmit={(e) => { e.preventDefault(); void create() }}>
            <input className={field} aria-label="话题标题" placeholder="比如：登录太慢" value={title} onChange={(e) => setTitle(e.target.value)} autoFocus />
            <div className="flex gap-2"><button className="btn small" disabled={!title.trim()}>建话题</button><button type="button" className="btn small ghost" onClick={() => setAdding(false)}>取消</button></div>
          </form>
        ) : (
          <button className="flex items-center justify-center gap-1.5 h-10 rounded-[12px] border border-dashed border-line-strong bg-transparent text-muted text-[13px] hover:border-accent" onClick={() => setAdding(true)}>
            <Icon name="plus" size={16} />新话题
          </button>
        )}
      </div>
      <div className="min-h-0 min-w-0 overflow-hidden">
        {shown ? <TopicDetail key={shown} id={shown} rev={rev} onPlan={onPlan} onBack={() => onTopic('')} botThread={botThread} /> : (
          <div className="grid place-items-center h-full text-muted text-[13px] max-[760px]:hidden"><span className="grid justify-items-center gap-2"><Icon name="bulb" size={28} />选一个话题</span></div>
        )}
      </div>
    </div>
  )
}

function TopicDetail({ id, rev, onPlan, onBack, botThread }: { id: string; rev: number; onPlan: (id: string) => void; onBack: () => void; botThread?: BotTopicThread }) {
  const { data, error } = useLoad(() => topicsApi.topic(id), [id, rev])
  const [thread, setThread] = useState<Thread | null>(null)
  const [closing, setClosing] = useState(false)
  const [reason, setReason] = useState('no_conclusion')
  const topic = data?.topic
  useEffect(() => {
    if (botThread || !topic?.thread_id) return
    let alive = true
    Promise.all([api.thread(topic.thread_id), loadThread(topic.thread_id)]).then(([t]) => { if (alive) setThread(t) }).catch(() => {})
    return () => { alive = false }
  }, [topic?.thread_id, !!botThread])
  if (error) return <p role="alert" className="text-[13px] text-muted p-4">{error}</p>
  if (!topic) return <p role="status" className="text-[13px] text-muted p-4">正在打开话题…</p>
  const send = (text: string, attachments: string[] = []) => api.send(topic.thread_id, text, undefined, attachments)
  const b = topic.board
  const header = (
    <div className="grid gap-2 px-4 py-3 border-b border-line" aria-label="看板">
      <div className="flex items-center gap-2 min-w-0">
        <button className="icon-btn min-[761px]:hidden" aria-label="返回话题列表" data-back onClick={onBack}><Icon name="back" size={18} /></button>
        <h2 className="m-0 text-[16px] font-semibold flex-1 min-w-0 overflow-hidden text-ellipsis whitespace-nowrap">{topic.title}</h2>
        <span className="pill flex-none">{topicStatus(topic)}</span>
      </div>
      <dl className="m-0 grid grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-1 text-[13px]" data-testid="topic-board">
        <dt className="text-muted">结论</dt><dd className="m-0">{b.conclusion || '还没有'}</dd>
        {b.open_questions.length > 0 && (<><dt className="text-muted">待定</dt><dd className="m-0">{b.open_questions.join('；')}</dd></>)}
        {b.rejected.length > 0 && (<><dt className="text-muted">否掉</dt><dd className="m-0">{b.rejected.map((r) => `${r.idea}（${r.reason}）`).join('；')}</dd></>)}
      </dl>
      <div className="flex flex-wrap items-center gap-2 text-[12.5px] text-muted">
        <span>线索 {data?.signals.length ?? 0} · 方案 {topic.plans.length} · 任务 {topic.tasks.length}</span>
        {topic.plans.map((p) => <button key={p.id} className="link accent text-[12.5px]" onClick={() => onPlan(p.id)}>《{p.title}》v{p.version} {planStatusText[p.status]}</button>)}
        <span className="flex-1"></span>
        {!botThread && topic.status === 'open' && !topic.plans.some((p) => p.status === 'pending' || p.status === 'draft') && (
          <button className="btn small" onClick={() => void send('可以出方案了，请起草一份方案。')}>出方案</button>
        )}
        {topic.status === 'open' && (closing ? (
          <span className="flex items-center gap-1.5">
            <select aria-label="结束原因" className="rounded-[9px] border border-line bg-panel px-2 py-1" value={reason} onChange={(e) => setReason(e.target.value)}>
              {['no_conclusion', 'shelved', 'rejected', 'resolved', 'direct'].map((r) => <option key={r} value={r}>{closeReasonText[r]}</option>)}
            </select>
            <button className="btn small ghost" onClick={() => void topicsApi.closeTopic(topic.id, reason).then(() => setClosing(false))}>结束</button>
          </span>
        ) : <button className="btn small ghost" onClick={() => setClosing(true)}>结束话题</button>)}
      </div>
      {topic.tasks.length > 0 && (
        <div className="flex flex-wrap gap-1.5" aria-label="话题的任务">
          {topic.tasks.map((t) => <span key={t.id} className="pill">{taskKindText[t.kind] ?? t.kind} · {t.title} · {helperStateText(t.state)}</span>)}
        </div>
      )}
    </div>
  )
  const botId = botThread?.find(topic.id)
  return (
    <div className="grid grid-rows-[auto_minmax(0,1fr)] h-full min-h-0">
      {header}
      {botThread ? (botId && botThread.open ? <div className="p-3"><button type="button" className="bc-btn" onClick={() => botThread.open?.(botId)}>打开讨论</button></div> : <p className="bc-fine p-3">暂无讨论会话</p>) : thread ? (
        <ChatView
          threadId={thread.id}

          title={topic.title}
          avatar={null}

          onSend={(text, attachments) => send(text, attachments)}
          placeholder="随时说一句，Sous 有想法或调研结果回来了再回复…"
          empty={<p className="text-[13px] text-muted m-0">这里是「{topic.title}」的讨论区。</p>}
          label={`话题 ${topic.title} 的讨论`}

        />
      ) : <p role="status" className="text-[13px] text-muted p-4">正在打开讨论…</p>}
    </div>
  )
}

function PlansPane({ project, rev, planId, onPlan }: { project: string; rev: number; planId: string; onPlan: (id: string) => void }) {
  const { data, error } = useLoad(() => topicsApi.plans(project), [project, rev])
  const plans = (data?.plans ?? []).filter((p: Plan) => p.status !== 'superseded' || p.id === planId)
  const shown = planId || plans.find((p) => p.status === 'pending')?.id || plans[0]?.id || ''
  return (
    <div className={pane}>
      <div className={`${listCol} ${planId ? 'max-[760px]:hidden' : ''}`} aria-label="方案">
        {error && <p role="alert" className="m-0 text-[13px] text-muted">{error}</p>}
        {!plans.length && <p className="m-0 p-3 text-[13px] text-muted">还没有方案。讨论成熟后，Sous 会在话题里起草。</p>}
        {plans.map((p) => (
          <button key={p.id} className={`grid gap-0.5 text-left rounded-[12px] px-3 py-2 min-h-[56px] border-0 ${p.id === shown ? 'bg-panel shadow-soft' : 'bg-transparent hover:bg-hover'}`} onClick={() => onPlan(p.id)}>
            <span className="text-[14px] font-medium overflow-hidden text-ellipsis whitespace-nowrap">{p.title} <span className="text-faint">v{p.version}</span></span>
            <span className={`text-[12px] ${p.status === 'pending' ? 'tone-accent font-semibold' : 'text-muted'}`}>{planStatusText[p.status]} · {p.body.tasks.length} 个任务</span>
          </button>
        ))}
      </div>
      <div className="min-h-0 min-w-0 overflow-y-auto p-5 max-[760px]:px-4">
        {shown ? <PlanDoc key={shown} id={shown} rev={rev} onOpenVersion={onPlan} /> : null}
      </div>
    </div>
  )
}

const filters: { status: SignalStatus; text: string }[] = [
  { status: 'pending', text: '待分拣' }, { status: 'needs_user', text: '待你判断' }, { status: 'topic', text: '已归入' }, { status: 'ignored', text: '已忽略' },
]

export function InboxPane({ project, rev, onTopic }: { project: string; rev: number; onTopic: (id: string) => void }) {
  const [status, setStatus] = useState<SignalStatus>('pending')
  const { data, error, reload } = useLoad(() => topicsApi.signals(project, status), [project, status, rev])
  const [text, setText] = useState('')
  const [busy, setBusy] = useState(false)
  const [note, setNote] = useState('')
  const [drag, setDrag] = useState(false)
  const files = useRef<HTMLInputElement>(null)
  const add = async (texts: string[], attachments: string[] = []) => {
    setBusy(true)
    setNote('')
    try {
      let added = 0
      let dup = 0
      for (const t of texts.length ? texts : ['']) {
        const r = await topicsApi.addSignal(project, t, attachments.length ? { attachments, source: 'manual' } : {})
        if (r.duplicate) dup++
        else added++
      }
      setNote(`收进 ${added} 条${dup ? `，${dup} 条重复已跳过` : ''}。Sous 会分批分拣。`)
      setText('')
      reload()
    } catch (e) {
      setNote((e as Error).message)
    } finally {
      setBusy(false)
    }
  }
  const addFiles = async (list: FileList | File[]) => {
    const ids: string[] = []
    for (const f of Array.from(list).slice(0, 10)) ids.push((await api.upload(f, f.name)).id)
    if (ids.length) await add([text.trim() || Array.from(list).map((f) => f.name).join('、')], ids)
  }
  const onDrop = (e: DragEvent) => {
    e.preventDefault()
    setDrag(false)
    if (e.dataTransfer.files.length) return void addFiles(e.dataTransfer.files)
    const t = e.dataTransfer.getData('text/plain')
    if (t.trim()) void add(splitSignals(t))
  }
  const signals: Signal[] = data?.signals ?? []
  return (
    <div className="grid grid-rows-[auto_auto_minmax(0,1fr)] h-full min-h-0 border-t border-line" aria-label="收件箱">
      <div className={`grid gap-2 p-4 ${drag ? 'bg-sunken' : ''}`} onDragOver={(e) => { e.preventDefault(); setDrag(true) }} onDragLeave={() => setDrag(false)} onDrop={onDrop}>
        <textarea className={`${field} min-h-[88px]`} aria-label="粘贴反馈" placeholder="粘贴用户反馈、bug 报告、聊天记录……多条之间空一行。也可以把截图和文件拖进来。" value={text} onChange={(e) => setText(e.target.value)} />
        <div className="flex items-center gap-2">
          <button className="btn small" disabled={busy || !text.trim()} onClick={() => void add(splitSignals(text))}>
            收进收件箱{splitSignals(text).length > 1 ? `（${splitSignals(text).length} 条）` : ''}
          </button>
          <button className="icon-btn" aria-label="添加文件" data-tip="添加截图或文件" onClick={() => files.current?.click()}><Icon name="paperclip" size={16} /></button>
          <input ref={files} type="file" multiple hidden onChange={(e) => { if (e.target.files) void addFiles(e.target.files) }} />
          {note && <span role="status" className="text-[12.5px] text-muted">{note}</span>}
        </div>
      </div>
      <div role="tablist" className="flex gap-1 px-4 pb-2">
        {filters.map((f) => (
          <button key={f.status} role="tab" aria-selected={status === f.status} className={`h-8 px-3 rounded-[10px] border-0 text-[13px] ${status === f.status ? 'bg-panel shadow-soft text-ink' : 'bg-transparent text-muted hover:text-ink'}`} onClick={() => setStatus(f.status)}>{f.text}</button>
        ))}
      </div>
      <div className="overflow-y-auto px-4 pb-4 grid gap-2 content-start">
        {error && <p role="alert" className="m-0 text-[13px] text-muted">{error}</p>}
        {!signals.length && <p className="m-0 text-[13px] text-muted">{status === 'ignored' ? '30 天内没有被忽略的线索。' : '这里是空的。'}</p>}
        {signals.map((s) => (
          <article key={s.id} className="card grid gap-1 px-3 py-2 grid-cols-[minmax(0,1fr)]" data-testid="signal">
            <div className="flex items-center gap-2 text-[12px] text-muted min-w-0">
              <span>{s.source}{s.author ? ` · ${s.author}` : ''}</span>
              {s.urgent && <span className="pill tone-danger">紧急</span>}
              <span className="pill">{signalStatusText[s.status]}</span>
              {s.kind && <span>{s.kind}</span>}
              <span className="flex-1"></span>
              <time className="tabular-nums">{new Date(s.created_at).toLocaleString('zh-CN', { month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit' })}</time>
            </div>
            <p className="m-0 text-[14px] whitespace-pre-wrap selectable line-clamp-4">{s.content}</p>
            {s.reason && <p className="m-0 text-[12.5px] text-muted">理由：{s.reason}</p>}
            <div className="flex gap-2">
              {s.topic_id && <button className="link accent text-[12.5px]" onClick={() => onTopic(s.topic_id!)}>打开话题</button>}
              {restorable(s) && <button className="btn small ghost" onClick={() => void topicsApi.restore(s.id).then(reload)}>恢复</button>}
            </div>
          </article>
        ))}
      </div>
    </div>
  )
}

/** How many signals of a project wait for triage or for the user. */
export function usePendingSignals(project: string, on = true): number {
  const rev = useTopicsRev()
  const [n, setN] = useState(0)
  useEffect(() => {
    if (!on || !project || project === 'misc') return
    let alive = true
    Promise.all([topicsApi.signals(project, 'pending'), topicsApi.signals(project, 'needs_user')])
      .then(([a, b]) => { if (alive) setN(a.signals.length + b.signals.length) })
      .catch(() => {})
    return () => { alive = false }
  }, [project, rev, on])
  return n
}
