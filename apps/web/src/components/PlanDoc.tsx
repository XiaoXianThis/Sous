// A plan as a document (topics-and-plans §4.3): the fixed sections, what
// changed against the previous version, comments on single paragraphs, and
// the one decision: 通过 / 改一下 / 否决.
import { useEffect, useState } from 'react'
import { helperStateText } from '../lib/helper-tasks'
import { useBotSession } from '../lib/bot-session'
import {
  changedParagraphs, deliveryText, paragraphs, planStatusText, removedParagraphs, SECTIONS, taskKindText, topicsApi,
  type PlanView, type Section,
} from '../lib/topics-plans'
import Icon from './Icon'

export function usePlan(id: string, rev = 0) {
  const [view, setView] = useState<PlanView | null>(null)
  const [error, setError] = useState('')
  useEffect(() => {
    let alive = true
    if (!id) return
    topicsApi.plan(id).then((v) => { if (alive) { setView(v); setError('') } }).catch((e: Error) => { if (alive) setError(e.message) })
    return () => { alive = false }
  }, [id, rev])
  return { view, setView, error }
}

export default function PlanDoc({ id, rev = 0, onOpenVersion }: { id: string; rev?: number; onOpenVersion?: (id: string) => void }) {
  const { view, setView, error } = usePlan(id, rev)
  const botChat = useBotSession().enabled
  const [commenting, setCommenting] = useState<{ section: Section; index: number } | null>(null)
  const [draft, setDraft] = useState('')
  const [mode, setMode] = useState<'' | 'change' | 'reject'>('')
  const [note, setNote] = useState('')
  const [closeTopic, setCloseTopic] = useState(false)
  const [busy, setBusy] = useState(false)
  const [actionError, setActionError] = useState('')
  if (error) return <p role="alert" className="text-[13px] text-muted p-4">{error}</p>
  if (!view) return <p role="status" className="text-[13px] text-muted p-4">正在打开方案…</p>
  const { plan, previous, comments } = view
  const pending = plan.status === 'pending'
  const act = async (fn: () => Promise<PlanView>) => {
    setBusy(true)
    setActionError('')
    try {
      setView(await fn())
      setMode('')
      setNote('')
    } catch (e) {
      setActionError((e as Error).message)
    } finally {
      setBusy(false)
    }
  }
  const addComment = () => {
    if (!commenting || !draft.trim()) return
    void act(() => topicsApi.comment(plan.id, commenting.section, commenting.index, draft.trim())).then(() => { setDraft(''); setCommenting(null) })
  }
  return (
    <article className="grid gap-4 grid-cols-[minmax(0,1fr)] min-w-0" aria-label={`方案 ${plan.title}`} data-testid="plan-doc">
      <header className="grid gap-1.5">
        <div className="flex items-center gap-2 min-w-0">
          <h2 className="m-0 text-[17px] font-semibold min-w-0 overflow-hidden text-ellipsis whitespace-nowrap">{plan.title}</h2>
          <span className="pill flex-none">v{plan.version}</span>
          <span className={`pill flex-none ${pending ? 'tone-accent' : ''}`}>{planStatusText[plan.status]}</span>
        </div>
        {view.versions.length > 1 && (
          <div className="flex flex-wrap gap-1.5 text-[12px] text-muted" aria-label="版本">
            {view.versions.map((v) => (
              <button key={v.id} className={`link text-[12px] ${v.id === plan.id ? 'font-semibold' : ''}`} disabled={v.id === plan.id} onClick={() => onOpenVersion?.(v.id)}>
                v{v.version} · {planStatusText[v.status]}
              </button>
            ))}
          </div>
        )}
        {plan.note && <p className="m-0 text-[12.5px] text-muted">这一版改了：{plan.note}</p>}
        {plan.approved_at ? <p className="m-0 text-[12.5px] text-muted">{plan.approved_via === 'main_chat' ? '由你在主对话中确认' : '由你在方案页确认'} · {new Date(plan.approved_at).toLocaleString('zh-CN')}</p> : null}
        {plan.reject_reason && <p className="m-0 text-[12.5px] text-muted">否决原因：{plan.reject_reason}</p>}
      </header>
      {SECTIONS.map(({ key, title }) => {
        const items = paragraphs(plan.body, key)
        const changed = changedParagraphs(previous?.body, plan.body, key)
        const removed = removedParagraphs(previous?.body, plan.body, key)
        return (
          <section key={key} className="grid gap-1.5" aria-label={title}>
            <h3 className="m-0 text-[13px] font-semibold text-muted">{title}</h3>
            {items.map((text, i) => {
              const mine = comments.filter((c) => c.section === key && c.index === i)
              return (
                <div key={i} className="grid gap-1 group">
                  <div className={`flex gap-2 items-start rounded-[9px] px-2 py-1.5 ${changed[i] ? 'bg-sunken border-l-[3px] border-accent' : ''}`} data-changed={changed[i] ? '' : undefined}>
                    <p className="m-0 flex-1 min-w-0 text-[14px] leading-relaxed whitespace-pre-wrap selectable">{text}</p>
                    <button className="icon-btn opacity-60 group-hover:opacity-100" aria-label={`评论 ${title} 第 ${i + 1} 段`} data-tip="评论这一段" onClick={() => { setCommenting({ section: key, index: i }); setDraft('') }}>
                      <Icon name="message" size={14} />
                    </button>
                  </div>
                  {mine.map((c) => <p key={c.id} className="m-0 ml-4 text-[12.5px] text-muted border-l-2 border-line pl-2">你：{c.text}</p>)}
                  {commenting?.section === key && commenting.index === i && (
                    <div className="ml-4 grid gap-1.5">
                      <textarea className="w-full rounded-[12px] border border-line bg-panel px-3 py-2 text-[14px] min-h-[64px]" aria-label="评论" value={draft} onChange={(e) => setDraft(e.target.value)} autoFocus />
                      <div className="flex gap-2">
                        <button className="btn small" disabled={busy || !draft.trim()} onClick={addComment}>添加评论</button>
                        <button className="btn small ghost" onClick={() => setCommenting(null)}>取消</button>
                      </div>
                    </div>
                  )}
                </div>
              )
            })}
            {removed.map((text, i) => <p key={`r${i}`} className="m-0 px-2 text-[13px] text-faint line-through" data-removed="">{text}</p>)}
          </section>
        )
      })}
      {view.tasks.length > 0 && (
        <section className="grid gap-1.5" aria-label="执行进度">
          <h3 className="m-0 text-[13px] font-semibold text-muted">执行进度 · {view.tasks.filter((t) => t.state === 'done' || t.state === 'merged').length}/{view.tasks.length}</h3>
          {view.tasks.map((t) => (
            <div key={t.id} className="flex items-center gap-2 text-[13px] min-w-0">
              <span className="pill flex-none">{taskKindText[t.kind] ?? t.kind}</span>
              <span className="min-w-0 flex-1 overflow-hidden text-ellipsis whitespace-nowrap">{t.title}</span>
              <span className="text-muted flex-none">{helperStateText(t.state)}</span>
            </div>
          ))}
        </section>
      )}
      {!botChat && plan.status === 'approved' && view.tasks.length === 0 && (
        <button className="btn justify-self-start" disabled={busy} onClick={() => void act(() => topicsApi.start(plan.id))}>开始执行</button>
      )}
      {pending && (
        <footer className="grid gap-2 border-t border-line pt-3">
          {plan.body.tasks?.length ? <p className="m-0 text-[12.5px] text-muted">{plan.body.tasks.length} 个任务 · {deliveryText[plan.body.delivery]}。通过后自动按顺序执行，这就是你需要做的唯一决定。</p>
            : <p className="m-0 text-[12.5px] text-muted">暂无拆分任务</p>}
          {mode === '' && (
            <div className="flex gap-2">
              <button className="btn" disabled={busy} onClick={() => void act(() => topicsApi.approve(plan.id, 'plan_page'))}>通过</button>
              <button className="btn ghost" disabled={busy} onClick={() => setMode('change')}>改一下</button>
              <button className="btn ghost" disabled={busy} onClick={() => setMode('reject')}>否决</button>
            </div>
          )}
          {mode === 'change' && (
            <div className="grid gap-1.5">
              <p className="m-0 text-[12.5px] text-muted">你在段落上写的 {comments.length} 条评论会交给 Sous 修订，出 v{plan.version + 1} 后再请你确认。</p>
              <textarea className="w-full rounded-[12px] border border-line bg-panel px-3 py-2 text-[14px] min-h-[64px]" aria-label="补充说明" placeholder="还有别的要改的吗（可以不填）" value={note} onChange={(e) => setNote(e.target.value)} />
              <div className="flex gap-2">
                <button className="btn" disabled={busy || (!comments.length && !note.trim())} onClick={() => void act(() => topicsApi.requestChanges(plan.id, note))}>交给 Sous 修订</button>
                <button className="btn ghost" onClick={() => setMode('')}>取消</button>
              </div>
            </div>
          )}
          {mode === 'reject' && (
            <div className="grid gap-1.5">
              <textarea className="w-full rounded-[12px] border border-line bg-panel px-3 py-2 text-[14px] min-h-[64px]" aria-label="否决原因" placeholder="一句原因（可以不填）" value={note} onChange={(e) => setNote(e.target.value)} />
              <label className="flex items-center gap-2 text-[13px]"><input type="checkbox" checked={closeTopic} onChange={(e) => setCloseTopic(e.target.checked)} />同时结束话题（未通过）</label>
              <div className="flex gap-2">
                <button className="btn" disabled={busy} onClick={() => void act(() => topicsApi.reject(plan.id, note, closeTopic))}>否决</button>
                <button className="btn ghost" onClick={() => setMode('')}>取消</button>
              </div>
            </div>
          )}
        </footer>
      )}
      {actionError && <p role="alert" className="m-0 text-[13px] tone-danger">{actionError}</p>}
    </article>
  )
}
