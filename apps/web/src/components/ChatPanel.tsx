import { useEffect } from 'react'
import { go, markSeen, newThread, openThread, send, ui, useChat, useUi, useWb } from '../lib/app'
import { newestSeq } from '../lib/chat-view'
import ChatView from './ChatView'
import { useDirectWorkspace } from '../lib/direct-workspace'
import { usePhone } from '../lib/phone'
import { usePrefs } from '../lib/prefs'
import Icon from './Icon'
import MeetingView from './MeetingView'
/** The main chat column: Sous, the lead, with every project in view. */
export default function ChatPanel({ onCollapse }: { onCollapse?: () => void }) {
  const workspace = useDirectWorkspace()
  const waitingForModel = workspace?.supervisor.state === 'unconfigured'
  const saveOnly = waitingForModel || workspace?.supervisor.state === 'unbound'
  const chatState = useChat()
  const uiState = useUi()
  const wbState = useWb()
  const phone = usePhone()
  const { advanced } = usePrefs()
  const threads = chatState.threads.filter((t) => !t.project_id && t.kind !== 'meeting')
  const thread = threads.find((t) => t.id === uiState.current)
  // The chat is read while it is on screen: the column open on a desktop, the tab on a phone.
  const visible = phone ? uiState.tab === 'chat' && !uiState.settings : uiState.chatOpen
  const newest = newestSeq(chatState.messages[uiState.current] ?? [])
  useEffect(() => {
    const mark = () => { if (visible && document.visibilityState === 'visible') markSeen(uiState.current, newest) }
    mark()
    document.addEventListener('visibilitychange', mark)
    return () => document.removeEventListener('visibilitychange', mark)
  }, [visible, uiState.current, newest])
  // A meeting takes over the column until its back button is pressed.
  if (uiState.meeting) return <MeetingView />
  // What the next message is about: the project or task on the workbench.
  const context = (() => {
    if (uiState.dropContext || !wbState.data) return null
    const r = uiState.route
    if (r.view === 'task') {
      const t = wbState.data.tasks.find((x) => x.id === r.id)
      return { icon: 'target', text: t ? t.title : '这个任务' }
    }
    if (r.view === 'project') {
      const p = wbState.data.projects.find((x) => x.id === r.id)
      return p ? { icon: 'folders', text: p.name } : null
    }
    return null
  })()
  return (
    <ChatView
      label="和 Sous 对话"
      threadId={uiState.current}
      threads={threads}
      title={!thread || thread.kind === 'main' ? 'Sous' : thread.title}
      avatar={
        <span className="grid place-items-center w-7 h-7 rounded-[9px] bg-brand text-white">
          <Icon name={thread && thread.kind !== 'main' ? 'chat' : 'cloche'} size={15} stroke={2} />
        </span>
      }
      threadLabel={(t) => (t.kind === 'main' ? '主对话' : t.title)}
      threadIcon={(t) => (t.kind === 'main' ? 'cloche' : 'chat')}
      onPick={openThread}
      onNew={newThread}
      onSend={send}
      onSendIn={(topic, text) => send(text, [], [], topic)}
      inbox
      context={context}
      onDropContext={() => {
        ui.state.dropContext = true
        ui.emit()
      }}
      placeholder={saveOnly ? '把想法留在这里…' : '和 Sous 说…'}
      empty={
        <>
          <img src="/icon.svg" alt="" width={48} height={48} className="rounded-[14px]" />
          <p className="text-[16px] font-semibold m-0">{uiState.greet ? '你好，我是 Sous' : saveOnly ? '这里是你的工作区' : '有什么要交给我的？'}</p>
          <p className="text-[13px] text-muted m-0 max-w-[280px]">{uiState.greet ? '模型已经选好。告诉我要做什么，我会安排助手去做，好了告诉你。'
            : waitingForModel ? '消息会先保存。选好模型后，Sous 才会回复。'
            : saveOnly ? '整理对话、记忆、项目与任务。历史保存在这台设备上。'
            : '说说要做的事。我会安排助手去做，做好了告诉你。'}</p>
        </>
      }
      actions={
        <>{advanced && uiState.current && <button className="icon-btn" aria-label="在现场里追踪" data-tip="在现场里追踪" onClick={() => go({view:'system',id:'thread:'+uiState.current})}><Icon name="system" size={18} /></button>}<button className="icon-btn" aria-label="记事本" onClick={() => { ui.state.notesOpen = true; ui.emit() }}><Icon name="note" size={18} /></button>{onCollapse && (
          <button className="icon-btn collapse-chat" aria-label="收起对话" data-tip="收起" data-tip-pos="bottom" onClick={onCollapse}><Icon name="panel" size={18} /></button>
        )}</>
      }
    />
  )
}
