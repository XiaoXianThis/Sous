import { useEffect, useRef, useState } from 'react'
import { Terminal } from '@xterm/xterm'
import '@xterm/xterm/css/xterm.css'
import { fromBase64, helpers, toBase64, type HelperAgent } from '../lib/helpers'
import Sheet from './Sheet'

/** A terminal for an agent's own sign-in command, running in the safe environment. */
export default function LoginTerminal({ agent, onClose }: { agent: HelperAgent; onClose: () => void }) {
  const box = useRef<HTMLDivElement>(null)
  const [state, setState] = useState<'starting' | 'running' | 'done'>('starting')
  const [error, setError] = useState('')

  useEffect(() => {
    let sid = ''
    let stop = false
    let offset = 0
    const css = getComputedStyle(document.documentElement)
    const term = new Terminal({
      cols: 100, rows: 24, fontSize: 13, convertEol: false, cursorBlink: true,
      theme: { background: css.getPropertyValue('--sunken').trim() || '#111', foreground: css.getPropertyValue('--ink').trim() || '#eee' },
    })
    if (box.current) term.open(box.current)
    term.focus()
    const input = term.onData((d) => { if (sid) void helpers.loginInput(sid, toBase64(d)).catch(() => {}) })
    ;(async () => {
      try {
        sid = (await helpers.login(agent.id)).session
        setState('running')
        while (!stop) {
          const c = await helpers.loginRead(sid, offset)
          if (c.data) term.write(fromBase64(c.data))
          offset = c.offset
          if (c.done) {
            setState('done')
            if (c.error) setError(c.error)
            break
          }
          await new Promise((r) => setTimeout(r, 400))
        }
      } catch (e) {
        if (!stop) {
          setError(e instanceof Error ? e.message : String(e))
          setState('done')
        }
      }
    })()
    return () => {
      stop = true
      input.dispose()
      term.dispose()
      if (sid) void helpers.loginEnd(sid).catch(() => {})
    }
  }, [agent.id])

  return (
    <Sheet title={`登录 ${agent.name}`} wide onClose={onClose}>
      <p className="m-0 text-sm text-muted">按提示操作：打开显示的链接完成登录，需要时把验证码粘贴回这里。链接可以直接选中复制。</p>
      <div ref={box} className="selectable rounded-[12px] bg-sunken p-2 overflow-auto" data-no-drag />
      <div className="flex items-center gap-2">
        <span className="text-[13px] text-muted flex-1">{state === 'starting' ? '正在启动…' : state === 'running' ? '登录进行中' : error || '登录命令已结束'}</span>
        <button type="button" className="btn small primary" onClick={onClose}>{state === 'done' ? '完成' : '关闭'}</button>
      </div>
    </Sheet>
  )
}
