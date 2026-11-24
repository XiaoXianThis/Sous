import { useCallback, useEffect, useState } from 'react'
import DirectWorkspace from './components/DirectWorkspace'
import { detectDirectWorkspace, expectsHostedWorkspace } from './lib/workspace-transport'
import type { Me } from './lib/types'
import { desktopPage } from './lib/desktop-workspace'

export default function App() {
  const [workspace, setWorkspace] = useState<Me | 'offline' | null>(null)
  const open = useCallback(async () => {
    setWorkspace(null)
    setWorkspace(await detectDirectWorkspace() ?? 'offline')
  }, [])
  useEffect(() => { void open() }, [open])
  if (workspace === 'offline') {
    const hosted = expectsHostedWorkspace()
    const desktop = desktopPage()
    return <main className="h-full grid place-content-center justify-items-center gap-3 p-6 text-center">
      <h1 className="m-0 text-xl font-semibold">{hosted ? '暂时连不上云工作区' : desktop ? '暂时连不上本机工作区' : '没有找到工作区'}</h1>
      <p className="m-0 text-sm text-muted">{hosted ? '确认网络可用后重试。此页面不会切换到其他工作区。' : desktop ? '可从 Sous 菜单重新打开工作台。不会切换到其他工作区。' : '请打开 Sous 桌面应用，或访问由工作区 Hub 提供的地址。'}</p>
      <button className="btn" onClick={() => void open()}>重新连接</button>
    </main>
  }
  if (workspace) return <DirectWorkspace initial={workspace} />
  return <div className="h-full grid place-content-center text-muted" role="status">正在打开工作区…</div>
}
