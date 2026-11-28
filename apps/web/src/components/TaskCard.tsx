import { confirmAction } from './ConfirmAction'
// One helper task in the chat (design §6.1): a card updated in place, with
// details, the changes and the actions its state allows.
import { useEffect, useState } from 'react'
import { useWb } from '../lib/app'
import { canOpenPath, openPath } from '../lib/desktop-bridge'
import {
  actionError, actionsFor, actionText, actOnHelper, elapsed, helperStateText, helperTone, isActive, refreshHelper, useHelpers,
  type HelperAction, type HelperTask,
} from '../lib/helper-tasks'
import type { Message } from '../lib/types'
import AutoWorkResult, { useAutoWork } from './AutoWorkResult'
import { ResultDialog } from './BotDialogs'
import Icon from './Icon'
import Markdown from './Markdown'
import { Clamp } from './Message'

const confirmFirst: Partial<Record<HelperAction, [string, string, string]>> = {
  discard: ['丢弃这次成果？', '丢弃后这次成果就没有了。', '丢弃'],
  undo: ['撤销合并？', '撤销后项目里的文件会恢复成合并前的样子。', '撤销合并'],
  cancel: ['叫停这个任务？', 'Sous 会停下并清理安全环境。', '叫停'],
}

/** Ticks once a minute so the elapsed time keeps up while a task runs. */
function useMinute(on: boolean) {
  const [, tick] = useState(0)
  useEffect(() => {
    if (!on) return
    const t = setInterval(() => tick((n) => n + 1), 60000)
    return () => clearInterval(t)
  }, [on])
}

export default function TaskCard({ id, report }: { id: string; report?: Message }) {
  const helpers = useHelpers()
  const wb = useWb()
  const task: HelperTask | undefined = helpers.tasks[id]
  const hubTask = wb.data?.tasks.find((t) => t.id === id)
  const [open, setOpen] = useState(false)
  const [result, setResult] = useState(false)
  const [busy, setBusy] = useState<HelperAction | ''>('')
  const [error, setError] = useState('')
  const state = task?.state ?? ''
  useMinute(isActive(state))
  const { work } = useAutoWork(id, open, task?.updated_at ?? 0)

  const title = task?.title || hubTask?.title || '任务'
  const project = wb.data?.projects.find((p) => p.id === (task?.project_id || hubTask?.project_id))?.name
  const actions = task && !task.merge ? actionsFor(task) : []

  async function review() {
    setError('')
    try { await refreshHelper(id); setResult(true) }
    catch (e) { setError((e as Error).message) }
  }

  async function act(a: HelperAction) {
    const ask = confirmFirst[a]
    if (ask) {
      confirmAction(...ask, async () => {
        try { await actOnHelper(id, a) } catch (e) { throw new Error(actionError(e, a)) }
      })
      return
    }
    setBusy(a)
    setError('')
    try {
      await actOnHelper(id, a)
    } catch (e) {
      setError(actionError(e, a))
    } finally {
      setBusy('')
    }
  }

  return (
    <article className="card grid grid-cols-[minmax(0,1fr)] min-w-0 px-3.5 py-2.5 gap-2" data-testid="task-card" data-state={state || undefined} aria-label={`任务：${title}`}>
      <button type="button" className="flex items-center gap-2 min-w-0 border-0 bg-transparent p-0 text-left" aria-expanded={open} onClick={() => setOpen(!open)}>
        <Icon name="target" size={15} className="text-muted flex-none" />
        <span className="min-w-0 overflow-hidden text-ellipsis whitespace-nowrap text-[13.5px] font-semibold">{title}</span>
        {project && <span className="min-w-0 overflow-hidden text-ellipsis whitespace-nowrap text-[12.5px] text-muted flex-shrink-[2]">· {project}</span>}
        <span className="flex-1"></span>
        {state && <span className={`pill tone-${helperTone(state)} flex-none`} data-testid="task-state">{isActive(state) && state === 'running' && <span className="w-1.5 h-1.5 rounded-full bg-current live-dot"></span>}{helperStateText(state)}</span>}
        {task && <span className="text-[12px] text-faint tabular-nums flex-none">{elapsed(task)}</span>}
        <Icon name="chevron" size={12} className={`flex-none text-faint transition-transform ${open ? 'rotate-180' : ''}`} />
      </button>
      {task?.phase && isActive(state) && <p className="m-0 text-[12.5px] text-muted">助手正在{task.phase}</p>}
      {!task && report && <p className="m-0 text-[13px] text-muted overflow-hidden text-ellipsis whitespace-nowrap">{report.content.split('\n').find((l) => l.trim())}</p>}
      {open && (
        <div className="grid grid-cols-[minmax(0,1fr)] gap-2.5 text-[13px] min-w-0 rise">
          {hubTask?.detail && (
            <section className="grid gap-1"><h4 className="m-0 text-[12.5px] text-muted font-medium">目标</h4><Clamp max={160} label="目标"><Markdown text={hubTask.detail} /></Clamp></section>
          )}
          {(task?.summary || report?.content) && (
            <section className="grid gap-1"><h4 className="m-0 text-[12.5px] text-muted font-medium">结果</h4><Clamp max={200} label="结果"><Markdown text={task?.summary || report!.content} /></Clamp></section>
          )}
          {task?.branch && <p className="m-0 flex items-center gap-1.5 text-muted"><Icon name="branch" size={14} />分支 <code>{task.branch}</code></p>}
          {task && task.changes > 0 && <p className="m-0 text-muted">{task.changes} 项改动{task.verify_exit === 0 ? ' · 检查通过' : task.verify_exit > 0 ? ` · 检查未通过（退出码 ${task.verify_exit}）` : ''}</p>}
          {work && <AutoWorkResult id={id} work={work} />}
          {canOpenPath() && (state === 'done' || state === 'merged') && (
            <button type="button" className="link justify-self-start" onClick={() => openPath('result', id)}>在访达中查看成果</button>
          )}
        </div>
      )}
      {error && <p className="m-0 text-[12.5px] text-danger" role="alert">{error}</p>}
      {task?.merge && <button type="button" className="link justify-self-start" onClick={() => void review()}>查看成果</button>}
      {result && task?.merge && <ResultDialog task={task} onClose={() => setResult(false)} />}
      {actions.length > 0 && (
        <div className="flex flex-wrap gap-2">
          {actions.map((a, i) => (
            <button key={a} type="button" className={`btn small ${i === 0 && a !== 'cancel' && a !== 'discard' ? '' : 'ghost'}`} disabled={!!busy} onClick={() => void act(a)}>
              {busy === a ? <Icon name="refresh" size={14} className="spin" /> : null}{actionText[a]}
            </button>
          ))}
        </div>
      )}
    </article>
  )
}
