import { useEffect, useState } from 'react'
import { ago } from '../lib/time'
import { loadProjectThreads, newProjectThread, pickProjectThread, sendToProject, useChat, useUi } from '../lib/app'
import type { Project, Task } from '../lib/types'
import ChatView from './ChatView'
import Icon from './Icon'
import MeetingView from './MeetingView'
import { BackButton } from './PhoneHeader'
import { usePhone } from '../lib/phone'
import { useDirectWorkspace } from '../lib/direct-workspace'
import { desktopPage } from '../lib/desktop-workspace'
import AutoProjectStatus from './AutoProjectStatus'

/**
 * sous, scoped to one project: its chats only see and touch this project. The
 * task selected in the project dialog goes along with each message.
 */
export default function ProjectChat({ project, task, onClose, onConfigureSupervisor }: { project: Project; task?: Task; onClose?: () => void; onConfigureSupervisor?: () => void }) {
  const chatState = useChat()
  const workspace = useDirectWorkspace()
  const phone = usePhone()
  const uiState = useUi()
  const [dropTask, setDropTask] = useState(false)
  const threads = chatState.threads.filter((t) => t.project_id === project.id && t.kind !== 'meeting')
  const threadId = uiState.projectThread[project.id] ?? ''
  const thread = threads.find((t) => t.id === threadId)

  useEffect(() => {
    void loadProjectThreads(project.id)
  }, [project.id])
  useEffect(() => setDropTask(false), [task?.id])

  const title = `${project.name} 的对话`
  const withTask = task && !dropTask
  // A meeting opened from one of this project's topics takes over the panel.
  if (uiState.meeting) return <MeetingView />
  return (
    <ChatView
      label={`和 sous 聊 ${project.name}`}
      threadId={threadId}
      threads={threads}
      title={thread && thread.title !== title ? thread.title : 'sous'}
      avatar={null}
      threadLabel={(t) => (t.title === title ? `对话 · ${ago(t.updated_at)}` : t.title)}
      threadIcon={() => 'chat'}
      onPick={(id) => pickProjectThread(project.id, id)}
      onNew={() => newProjectThread(project.id, title)}
      onSend={(text, attachments, mentions) => sendToProject(project.id, title, text, withTask ? { task_id: task.id } : undefined, attachments, mentions)}
      onSendIn={(topic, text) => sendToProject(project.id, title, text, withTask ? { task_id: task.id } : undefined, [], [], topic)}
      context={withTask ? { icon: 'target', text: task.title } : { icon: 'folder', text: project.name }}
      onDropContext={withTask ? () => setDropTask(true) : undefined}
      onConfigureSupervisor={onConfigureSupervisor}
      placeholder={`聊聊 ${project.name} 的事…`}
      footerNotice={workspace?.local_auto_work && desktopPage() && project.id !== 'misc' && <AutoProjectStatus key={project.id} id={project.id} generation={workspace.supervisor.generation} />}
      empty={
        <>
          <p className="text-[15px] font-semibold m-0">和 sous 聊 {project.name}</p>
          <p className="text-[13px] text-muted m-0 max-w-[260px]">{workspace?.local_auto_work && project.id !== 'misc' ? '说出要做什么。启用本机自动工作后，Sous 会安排助手在安全环境里做，好了告诉你。' : '这里的对话只看得到、也只会动这个项目：建的任务都归到它下面。'}</p>
        </>
      }
      // On a phone the chat covers the project page, so it leads with a back button.
      leading={phone && onClose ? <BackButton label="返回项目" onClick={onClose} /> : undefined}
      actions={
        <>
          {onClose && !phone && (
            <button className="icon-btn" data-back aria-label="收起项目对话" data-tip="收起对话" data-tip-pos="bottom" onClick={onClose}><Icon name="panel" size={18} /></button>
          )}
        </>
      }
    />
  )
}
