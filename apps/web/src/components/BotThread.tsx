import { confirmAction } from './ConfirmAction'
import { useEffect, useRef, useState } from 'react'
import { api } from '../lib/api'
import { useChat } from '../lib/app'
import { autoLog } from '../lib/auto-work'
import { latestReport } from '../lib/chat-view'
import { actionError, actionsFor, actOnHelper, type HelperTask } from '../lib/helper-tasks'
import type { Talk } from '../lib/types'
import { helperLabel } from '../lib/bot-scene'
import { BotBubble, clock, EventLine, HelperStatus, IconButton } from './BotParts'
import Icon from './Icon'
import Markdown from './Markdown'

export default function BotThread({ task, name, supervisor, onBack, onResult, onTeam }: {
  task: HelperTask; name: string; supervisor: boolean; onBack: () => void; onResult: () => void; onTeam: () => void
}) {
  const messages = useChat().messages[task.thread_id] ?? []
  const report = latestReport(messages, task.id)
  const [talk, setTalk] = useState<Talk[]>([])
  const summary = task.summary || report?.content || ''
  const freshSummary = summary && !talk.some((entry) => entry.text === summary)
  const [logOpen, setLogOpen] = useState(false)
  const [log, setLog] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const scroller = useRef<HTMLDivElement>(null)
  useEffect(() => {
    let alive = true
    void api.taskTalk(task.id).then((v) => { if (alive) setTalk(v.talk ?? []) }, () => {})
    return () => { alive = false }
  }, [task.id, task.updated_at])
  useEffect(() => {
    if (!logOpen) return
    let alive = true
    void autoLog(task.id).then((v) => { if (alive) setLog(v.text) }, () => { if (alive) setLog('') })
    return () => { alive = false }
  }, [task.id, task.updated_at, logOpen])
  const actions = actionsFor(task)
  async function act(action: 'confirm' | 'cancel') {
    if (action === 'cancel') {
      confirmAction('叫停这个任务？', '助手会停下这一轮，已有的改动保留在副本里，不会合并。', '叫停', () => actOnHelper(task.id, action))
      return
    }
    setError(''); setBusy(true)
    try { await actOnHelper(task.id, action) }
    catch (e) { setError(actionError(e, action)) }
    finally { setBusy(false) }
  }
  return <main className="bc-chat" aria-label="子 agent 线程">
    <header className="bc-bar bc-chat-header">
      <IconButton icon="previous" label={`返回${name}`} data-back onClick={onBack} />
      <div className="bc-crumbs bc-grow"><button type="button" className="bc-crumb bc-ell" onClick={onBack}>{name}</button><span className="bc-fine">/</span>
        <strong className="bc-ell">{helperLabel(task)}</strong><span className="bc-pill"><HelperStatus task={task} /></span>
      </div>
      <div className="bc-chat-actions">
        <IconButton icon="panel" label="团队栏" className="bc-phone-only" onClick={onTeam} />
        <IconButton icon="file" label="文件" onClick={onResult} />
        <IconButton icon="stop" label="叫停" onClick={() => void act('cancel')} disabled={busy || !actions.includes('cancel')} />
      </div>
    </header>
    <div className="bc-timeline bc-scroll" ref={scroller}>
      <div className="bc-messages">
        {talk.map((entry, i) => {
          const agent = !['supervisor', 'user', 'sous'].includes(entry.from)
          const instruction = entry.kind === 'prompt' && !agent
          return <BotBubble key={`${entry.seq}:${i}`} name={name} agent={agent ? entry.agent ?? task.helper : undefined} supervisor={supervisor && !agent}
            grouped={i > 0 && talk[i - 1].from === entry.from} instruction={instruction ? clock(entry.ts) : undefined}
            type={instruction ? { icon: 'forward', label: '委派' } : entry.kind === 'ask' ? { icon: 'ask', label: '提问' } : entry.kind === 'report' ? { icon: 'report', label: '汇报' } : undefined}>
            <Markdown text={entry.text || entry.title} />
          </BotBubble>
        })}
        {task.kind && <EventLine>{task.title} · {clock(task.created_at)}</EventLine>}
        {freshSummary && <BotBubble name={name} agent={task.summary ? task.helper : undefined} type={{ icon: 'report', label: '汇报' }}>
          <Markdown text={summary} />
        </BotBubble>}
        {!talk.length && !summary && <p className="bc-fine text-center">暂无助手消息</p>}
        <details className="bc-tool-fold bc-fine" onToggle={(e) => { if (e.currentTarget.open) setLogOpen(true) }}>
          <summary>执行记录</summary><pre className="bc-mono whitespace-pre-wrap break-all selectable">{log || '暂无执行记录'}</pre>
        </details>
        {actions.includes('confirm') && <div className="bc-actions"><button type="button" className="bc-btn bc-primary" disabled={busy} onClick={() => void act('confirm')}>确认开始</button></div>}
        {error && <p role="alert" className="bc-fine">{error}</p>}
      </div>
    </div>
    <div className="bc-compose">
      <div className="bc-composer">
        <div className="bc-compose-top"><button type="button" className="bc-pill" onClick={onBack}>对 {helperLabel(task)}</button></div>
        <textarea className="bc-draft" rows={1} disabled aria-label="发消息给助手" placeholder="暂不支持向此助手发送消息" />
        <div className="bc-compose-tools"><IconButton icon="plus" label="附件" disabled /><button type="button" className="bc-icon-btn bc-send bc-primary" disabled aria-label="发送"><Icon name="send" size={16} /></button></div>
      </div>
    </div>
  </main>
}
