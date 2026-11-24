import { useEffect, useState } from 'react'
import { autoProject, type AutoProject } from '../lib/auto-work'
import { manageDesktopAutoProject } from '../lib/desktop-workspace'

export default function AutoProjectStatus({ id, generation }: { id: string; generation?: number }) {
  const [view, setView] = useState<AutoProject>()
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  useEffect(() => {
    let live = true
    autoProject(id).then(v => { if (live) setView(v) }).catch(() => { if (live) setError('暂时无法读取本机执行状态。') })
    return () => { live = false }
  }, [id, generation])

  async function change(revoke: boolean) {
    setBusy(true)
    setError('')
    try {
      await manageDesktopAutoProject(id, revoke)
      setView(await autoProject(id))
    } catch (e) { setError((e as Error).message) }
    finally { setBusy(false) }
  }

  if (!view && !error) return null
  return <div className="grid gap-1 text-[12.5px] text-muted px-2" aria-label="本机自动工作">
    {view && <div className="flex items-baseline justify-between gap-2 flex-wrap">
      <span>{view.problem ?? (view.enabled ? '助手可以在这个项目干活 · 成果会放在新分支里' : '允许助手访问这个文件夹后，发消息就能交办任务。')}</span>
      {(view.ready || view.enabled) && <button type="button" className="link" disabled={busy} onClick={() => void change(view.enabled)}>{view.enabled ? '撤销访问' : '允许助手访问'}</button>}
    </div>}
    {error && <p role="alert" className="m-0 text-danger">{error}</p>}
  </div>
}
