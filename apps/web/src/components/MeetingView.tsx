import { useEffect, useState } from 'react'
import { api } from '../lib/api'
import { loadThread, ui, useUi } from '../lib/app'
import type { Thread } from '../lib/types'
import ChatView from './ChatView'
import Icon from './Icon'

/** Published minutes can still link to their original, now read-only thread. */
export default function MeetingView() {
  const { meeting: id, meetingSeq } = useUi()
  const [meeting, setMeeting] = useState<Thread | null>(null)
  const [error, setError] = useState('')
  const back = () => { ui.state.meeting = ''; ui.state.meetingSeq = 0; ui.emit() }

  useEffect(() => {
    let alive = true
    setError('')
    Promise.all([api.thread(id), loadThread(id)]).then(([thread]) => {
      if (alive) setMeeting(thread)
    }).catch((e: Error) => { if (alive) setError(e.message) })
    return () => { alive = false }
  }, [id])

  const backButton = <button className="icon-btn" aria-label="回到对话" onClick={back}><Icon name="back" size={18} /></button>
  if (meeting?.id !== id || error) return (
    <section className="grid place-content-center justify-items-center h-full text-[13px] text-muted" aria-label="会议记录">
      {backButton}
      <p role={error ? 'alert' : 'status'}>{error || '正在打开会议记录…'}</p>
    </section>
  )

  return <ChatView
    threadId={id}
    threads={[meeting]}
    title={`会议记录 · ${meeting.title}`}
    avatar={null}
    threadLabel={(t) => t.title}
    threadIcon={() => 'meeting'}
    onPick={() => {}}
    onNew={() => {}}
    onSend={async () => {}}
    placeholder=""
    empty={<p className="text-[13px] text-muted m-0">没有保存的会议消息。</p>}
    leading={backButton}
    disabled
    focusSeq={meetingSeq}
    label="会议记录"
    picker={false}
  />
}
