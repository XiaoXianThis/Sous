import { lazy, Suspense, useCallback, useEffect, useState } from 'react'
import { helpers, sourceLabel, type HelperAgent, type HelperSource, type HelpersView } from '../lib/helpers'
import AgentIcon from './AgentIcon'
import Icon from './Icon'

const control = 'min-w-0 w-full rounded-[9px] border border-line-strong bg-page px-3 py-2 text-[16px] font-normal'

const LoginTerminal = lazy(() => import('./LoginTerminal'))

/** Settings → 模型 → 助手: install agents, pick the default and where each gets its model. */
export default function Helpers() {
  const [view, setView] = useState<HelpersView | null>(null)
  const [error, setError] = useState('')
  const [login, setLogin] = useState<HelperAgent | null>(null)
  const [refreshing, setRefreshing] = useState(false)

  const load = useCallback(async (refresh = false) => {
    try {
      setView(await helpers.get(refresh))
      setError('')
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e))
    }
  }, [])
  useEffect(() => { void load() }, [load])
  const busy = view?.agents.some((a) => a.busy)
  useEffect(() => {
    if (!busy) return
    const t = setInterval(() => void load(), 1500)
    return () => clearInterval(t)
  }, [busy, load])

  const act = async (f: () => Promise<HelpersView>) => {
    try {
      setView(await f())
      setError('')
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e))
    }
  }

  if (!view) return <p className="m-0 text-sm text-muted">{error || '正在读取助手…'}</p>
  return (
    <div className="grid gap-4 max-w-[720px]">
      <div className="flex items-start gap-3">
        <p className="m-0 text-sm text-muted flex-1">助手在本机的安全环境里干活。装好后一直可用，不用每次重装；没装的默认助手会在第一次派活时自动安装。</p>
        <button type="button" className="icon-btn" aria-label="刷新" data-tip="刷新安装状态" disabled={refreshing}
          onClick={async () => { setRefreshing(true); await load(true); setRefreshing(false) }}>
          <Icon name="refresh" size={16} />
        </button>
      </div>
      {(error || view.problem) && <p className="m-0 text-sm tone-danger" role="alert">{error || view.problem}</p>}
      <ul className="grid gap-2 m-0 p-0 list-none">
        {view.agents.map((a) => (
          <AgentRow key={a.id} a={a} isDefault={view.default === a.id}
            onDefault={() => act(() => helpers.update({ default: a.id }))}
            onInstall={() => act(() => (a.installed ? helpers.uninstall(a.id) : helpers.install(a.id)))}
            onSource={(s) => act(() => helpers.setAgent(a.id, s, a.model ?? ''))}
            onModel={(m) => act(() => helpers.setAgent(a.id, a.source, m))}
            onKey={(k) => act(() => helpers.setKey(a.id, k))}
            onLogin={() => setLogin(a)} />
        ))}
        <li className="card p-3 flex items-center gap-3 min-h-[64px]">
          <AgentIcon name="sous" size={22} />
          <div className="flex-1 min-w-0">
            <div className="text-sm font-semibold">lite</div>
            <div className="text-[13px] text-muted">内置的轻量助手，不用安装，用 Sous 的模型。需要验收命令。</div>
          </div>
          <DefaultButton on={view.default === 'lite'} onPick={() => act(() => helpers.update({ default: 'lite' }))} />
        </li>
      </ul>
      <section className="grid gap-2">
        <h3 className="m-0 text-sm font-semibold">合并和联网</h3>
        <label className="flex items-center gap-2 text-sm">
          <input type="checkbox" checked={view.auto_merge} onChange={(e) => act(() => helpers.update({ auto_merge: e.target.checked }))} />
          做完的改动由 Sous 审查后自动合并到项目
        </label>
        <p className="m-0 text-[13px] text-muted pl-6">改了脚本、构建、CI 或编辑器配置的不会自动合并，留在分支上等你决定。</p>
        <label className="flex items-center gap-2 text-sm">
          <input type="checkbox" checked={view.network === 'limited'} onChange={(e) => act(() => helpers.update({ network: e.target.checked ? 'limited' : 'open' }))} />
          只允许访问包源、代码托管和助手的官方服务
        </label>
        <p className="m-0 text-[13px] text-muted pl-6">默认可以访问全部公网，本机和局域网始终不能访问。改动在安全环境下次启动时生效。</p>
      </section>
      <p className="m-0 text-[12px] text-muted">用助手自己的账号时，登录状态保存在安全环境里，所有项目共用；项目里的恶意代码可能读到它。</p>
      {login && (
        <Suspense fallback={null}>
          <LoginTerminal agent={login} onClose={() => { setLogin(null); void load(true) }} />
        </Suspense>
      )}
    </div>
  )
}

function DefaultButton({ on, onPick }: { on: boolean; onPick: () => void }) {
  return on
    ? <span className="pill tone-success text-[12px]"><Icon name="check" size={12} />默认</span>
    : <button type="button" className="btn small" onClick={onPick}>设为默认</button>
}

function AgentRow({ a, isDefault, onDefault, onInstall, onSource, onModel, onKey, onLogin }: {
  a: HelperAgent
  isDefault: boolean
  onDefault: () => void
  onInstall: () => void
  onSource: (s: HelperSource) => void
  onModel: (m: string) => void
  onKey: (k: string) => void
  onLogin: () => void
}) {
  const [open, setOpen] = useState(false)
  const [key, setKey] = useState('')
  const [model, setModel] = useState(a.model ?? '')
  const status = a.busy === 'install' ? '安装中…' : a.busy === 'uninstall' ? '卸载中…' : a.installed ? '已安装' : '未安装'
  return (
    <li className="card p-3 grid gap-2">
      <div className="flex items-center gap-3 min-h-[40px]">
        <AgentIcon name={a.id} size={22} />
        <div className="flex-1 min-w-0">
          <div className="text-sm font-semibold">{a.name}</div>
          <div className="text-[13px] text-muted">{status} · {sourceLabel(a.source)}</div>
        </div>
        {a.installed && !a.busy && <DefaultButton on={isDefault} onPick={onDefault} />}
        <button type="button" className={`btn small ${a.installed ? '' : 'primary'}`} disabled={!!a.busy} onClick={onInstall}>
          {a.installed ? '卸载' : '安装'}
        </button>
        <button type="button" className="icon-btn" aria-label={`${a.name} 的设置`} aria-expanded={open} onClick={() => setOpen(!open)}>
          <Icon name="chevron" size={16} className={open ? 'rotate-180' : ''} />
        </button>
      </div>
      {a.error && !a.busy && <p className="m-0 text-[13px] tone-danger">{a.error}</p>}
      {a.busy && a.log && <pre className="m-0 text-[12px] text-muted max-h-24 overflow-auto whitespace-pre-wrap">{a.log.split('\n').slice(-4).join('\n')}</pre>}
      {open && (
        <div className="grid gap-2 pl-[34px]">
          <div className="flex flex-wrap gap-2" role="radiogroup" aria-label="模型来源">
            {a.sources.map((s) => (
              <label key={s} className="flex items-center gap-1.5 text-sm">
                <input type="radio" name={`source-${a.id}`} checked={a.source === s} onChange={() => onSource(s)} />
                {sourceLabel(s)}
              </label>
            ))}
          </div>
          {a.source === 'sous' && (
            <div className="flex items-center gap-2">
              <input className={`${control} flex-1`} placeholder="模型名（留空跟负责人一样）" value={model} onChange={(e) => setModel(e.target.value)} />
              <button type="button" className="btn small" onClick={() => onModel(model.trim())}>保存</button>
            </div>
          )}
          {a.source === 'account' && <>
            <div className="flex flex-wrap items-center gap-2">
              {a.can_login && <button type="button" className="btn small" disabled={!a.installed} onClick={onLogin}>登录账号</button>}
              {!a.installed && <span className="text-[13px] text-muted">先安装再登录</span>}
            </div>
            {a.key_env && (
              <div className="flex items-center gap-2">
                <input className={`${control} flex-1`} type="password" autoComplete="off" placeholder={a.has_key ? '已填写，输入新的可替换' : `或者填 ${a.key_env}`} value={key} onChange={(e) => setKey(e.target.value)} />
                <button type="button" className="btn small" disabled={!key.trim()} onClick={() => { onKey(key.trim()); setKey('') }}>保存</button>
                {a.has_key && <button type="button" className="btn small" onClick={() => onKey('')}>清除</button>}
              </div>
            )}
          </>}
        </div>
      )}
    </li>
  )
}
