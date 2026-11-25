import { useEffect, useState } from 'react'
import { api } from '../lib/api'
import { loadOverview, showProject, ui, useUi, useWb } from '../lib/app'
import { canExportDiagnostics, canPickProject, exportDiagnostics, hasDesktop, pickProject } from '../lib/desktop-bridge'
import { setPrefs, usePrefs } from '../lib/prefs'
import type { SupervisorModelView } from '../lib/types'
import CloudAccount from './CloudAccount'
import Helpers from './Helpers'
import ModelSetup from './ModelSetup'
import ProjectEditor from './ProjectEditor'
import { useDirectWorkspace } from '../lib/direct-workspace'
import { usePhone } from '../lib/phone'
import { setTheme, useTheme, type ThemePref } from '../lib/theme'
import Icon from './Icon'
import Memories from './Memories'
import { ExternalMCPConnections } from './ExternalMCP'
import Personas from './Personas'
import PhoneHeader, { BackButton } from './PhoneHeader'
import Schedules from './Schedules'
import LocalSupervisor from './LocalSupervisor'
import { SheetPageContext } from './Sheet'
import { Dialog, DialogContent, DialogTitle } from './ui/dialog'
import Usage from './Usage'
import SystemList from './SystemList'
import Versions from './Versions'

// Four tabs (design §8); some have pages of their own, shown as a row of
// small tabs. ui.settings is "tab", "tab:page" or "general:advanced:page".
type Sub = { key: string; text: string }
const allTabs = [
  { key: 'model', text: '模型', icon: 'brain' },
  { key: 'projects', text: '项目', icon: 'folders' },
  { key: 'account', text: '账号与设备', icon: 'key' },
  { key: 'general', text: '通用', icon: 'settings' },
]
const subs: Record<string, Sub[]> = {
  model: [{ key: 'lead', text: '负责人模型' }, { key: 'helpers', text: '助手' }, { key: 'usage', text: '用量' }],
  general: [{ key: 'basic', text: '常规' }, { key: 'memories', text: '记忆' }, { key: 'schedules', text: '定时任务' }, { key: 'advanced', text: '高级' }],
}
const advancedPages: Sub[] = [
  { key: 'connection', text: '负责人连接' },
  { key: 'personas', text: '预设' },
  { key: 'machines', text: '机器' },
  { key: 'system', text: '系统状态' },
  { key: 'external-mcp', text: '外部连接' },
]
/** Old page names (links, tests, other code) and where they live now. */
const legacy: Record<string, string> = {
  supervisor: 'general:advanced:connection',
  machines: 'general:advanced:machines',
  personas: 'general:advanced:personas',
  'external-mcp': 'general:advanced:external-mcp',
  system: 'general:advanced:system',
  schedules: 'general:schedules',
  memories: 'general:memories',
  usage: 'model:usage',
  settings: 'general',
  appearance: 'general',
}
/** Splits a settings key into its tab, page and advanced page. */
export function settingsPath(key: string): { tab: string; sub: string; adv: string } {
  const [tab, sub = '', adv = ''] = (legacy[key] ?? key).split(':')
  return { tab, sub, adv }
}
const statusText = { connecting: '连接中', online: '已连接', offline: '离线，正在重连' }

function Tabs({ list, current, onPick, label }: { list: Sub[]; current: string; onPick: (k: string) => void; label: string }) {
  return (
    <div className="inline-flex flex-wrap p-0.5 rounded-[10px] bg-sunken mb-4" role="tablist" aria-label={label}>
      {list.map((t) => (
        <button key={t.key} role="tab" aria-selected={current === t.key}
          className={`h-7 px-2.5 rounded-[8px] text-[13px] border-0 ${current === t.key ? 'bg-panel shadow-soft font-semibold text-ink' : 'bg-transparent text-muted hover:text-ink'}`}
          onClick={() => onPick(t.key)}>{t.text}</button>
      ))}
    </div>
  )
}

function Choice<T extends string>({ label, value, options, onChange }: { label: string; value: T; options: { key: T; text: string; detail?: string }[]; onChange: (v: T) => void }) {
  return (
    <fieldset className="m-0 p-0 border-0 grid gap-1">
      <legend className="p-0 mb-1.5 text-sm font-semibold">{label}</legend>
      {options.map((o) => (
        <label key={o.key} className={`grid grid-cols-[auto_1fr] gap-2 items-start rounded-xl px-3 py-2 cursor-pointer ${value === o.key ? 'bg-sunken' : 'hover:bg-hover'}`}>
          <input className="mt-1" type="radio" checked={value === o.key} onChange={() => onChange(o.key)} />
          <span className="grid gap-0.5"><span className="text-sm font-medium">{o.text}</span>{o.detail && <span className="text-[12.5px] text-muted">{o.detail}</span>}</span>
        </label>
      ))}
    </fieldset>
  )
}

/** Settings → 模型: the shared provider form, starting on the saved model. */
function ModelPage() {
  const binding = useDirectWorkspace()?.supervisor
  const [view, setView] = useState<SupervisorModelView | null | undefined>(undefined)
  const managed = !!binding?.choices && binding.generation !== undefined
  useEffect(() => {
    if (!managed) return
    let live = true
    api.supervisorModel().then((v) => { if (live) setView(v) }, () => { if (live) setView(null) })
    return () => { live = false }
  }, [managed, binding?.generation])
  if (!managed) return <p className="m-0 text-sm text-muted">这个工作区的模型由管理员设置。</p>
  if (view === undefined) return <p className="m-0 text-sm text-muted" role="status">正在读取模型设置…</p>
  return (
    <div className="grid gap-4">
      {view?.configured && <p className="m-0 text-sm text-muted">现在用的是 <strong className="text-ink">{view.model}</strong>。要换就在下面重新选。</p>}
      {binding?.notice && <p className="m-0 text-sm text-danger" role="status">{binding.notice}</p>}
      <ModelSetup current={view ?? undefined} />
    </div>
  )
}

function ProjectsPage({ onClose }: { onClose: () => void }) {
  const wb = useWb()
  const [adding, setAdding] = useState(false)
  const [error, setError] = useState('')
  const projects = (wb.data?.projects ?? []).filter((p) => !p.archived_at && p.id !== 'misc')
  async function add() {
    if (!canPickProject()) return setAdding(true)
    setError('')
    try {
      const r = await pickProject()
      if (r) { await loadOverview(); showProject(r.projectId); onClose() }
    } catch {
      setError('没能添加这个文件夹，请再试一次。')
    }
  }
  return (
    <div className="grid gap-3 max-w-[560px]">
      <div className="flex items-center gap-2">
        <p className="m-0 text-sm text-muted flex-1">Sous 的助手只会在安全环境里使用你添加的文件夹的副本。</p>
        <button type="button" className="btn small" onClick={() => void add()}><Icon name="plus" size={15} />添加项目</button>
      </div>
      {error && <p className="m-0 text-sm text-danger" role="alert">{error}</p>}
      {projects.length === 0 ? <p className="m-0 text-sm text-muted">还没有项目。</p> : (
        <ul className="m-0 p-0 list-none grid gap-1.5" aria-label="项目列表">
          {projects.map((p) => (
            <li key={p.id} className="card flex items-center gap-2 px-3.5 py-2.5 min-w-0">
              <span className="min-w-0 flex-1 overflow-hidden text-ellipsis whitespace-nowrap text-sm font-medium">{p.name}</span>
              <button type="button" className="btn small ghost" onClick={() => { showProject(p.id); onClose() }}>打开</button>
            </li>
          ))}
        </ul>
      )}
      {adding && <SheetPageContext.Provider value={false}><ProjectEditor onClose={() => setAdding(false)} /></SheetPageContext.Provider>}
    </div>
  )
}

function AccountPage({ onLogout }: { onLogout: () => void }) {
  const workspace = useDirectWorkspace()
  const uiState = useUi()
  return (
    <div className="grid gap-4 max-w-[560px]">
      <div className="card p-4 flex items-center gap-3">
        <img src="/icon.svg" alt="" width={40} height={40} className="rounded-[12px]" />
        <div className="grid leading-tight">
          <strong className="text-[15px]">{workspace?.hosted_workspace ? '云端' : '本机'}</strong>
          <span className="flex gap-1.5 items-center text-[12.5px] text-muted mt-1">
            <span className={`w-2 h-2 rounded-full ${uiState.status === 'online' ? 'bg-ok' : uiState.status === 'offline' ? 'bg-danger' : 'bg-faint'}`}></span>
            {statusText[uiState.status]}
          </span>
        </div>
      </div>
      {!workspace?.hosted_workspace && workspace?.supervisor?.choices ? <CloudAccount /> : (
        <section className="grid gap-1">
          <h3 className="m-0 text-sm font-semibold">Sous 云与手机</h3>
          <p className="m-0 text-sm text-muted">登录 Sous 云后可以在手机上查看进度、电脑关机时也继续干活。即将推出。</p>
        </section>
      )}
      <button className="btn ghost justify-self-start hover:!text-danger" onClick={onLogout}><Icon name="lock" size={15} />锁定</button>
    </div>
  )
}

function BasicPage() {
  const p = usePrefs()
  const [permission, setPermission] = useState(() => (typeof Notification === 'undefined' ? 'unsupported' : Notification.permission))
  const [diag, setDiag] = useState('')
  return (
    <div className="grid gap-7 max-w-[560px]">
      <section className="grid gap-2"><h3 className="m-0 text-sm font-semibold">外观</h3><Appearance /></section>
      <section className="grid gap-2">
        <Choice label="通知" value={p.notify} onChange={(notify) => setPrefs({ notify })} options={[
          { key: 'all', text: '全部通知', detail: '提醒、提问和任务失败时通知你。普通回复只记未读。' },
          { key: 'decisions', text: '只在需要我决定时通知' },
          { key: 'off', text: '关闭（勿扰）' },
        ]} />
        {!hasDesktop() && permission === 'default' && (
          <button type="button" className="btn small ghost justify-self-start" onClick={() => { void Notification.requestPermission().then(setPermission) }}>允许浏览器通知</button>
        )}
        {!hasDesktop() && permission === 'denied' && <p className="m-0 text-[12.5px] text-muted">浏览器已拒绝通知，可在浏览器的网站设置里打开。</p>}
      </section>
      <Choice label="详细程度" value={p.verbosity} onChange={(verbosity) => setPrefs({ verbosity })} options={[
        { key: 'brief', text: '简洁', detail: '只显示消息和任务卡片。' },
        { key: 'standard', text: '标准', detail: '另外显示 Sous 的步骤摘要。' },
        { key: 'all', text: '全部', detail: '显示工具调用、思考过程和系统事件，调试时用。' },
      ]} />
      <section className="grid gap-2">
        <h3 className="m-0 text-sm font-semibold">隐私</h3>
        <p className="m-0 text-sm text-muted leading-relaxed">你的对话和所选项目的片段会发给你选的模型服务。助手在安全环境里工作，密钥不会进入安全环境。崩溃报告和使用统计默认关闭。</p>
        {canExportDiagnostics() && <div className="flex items-center gap-2">
          <button type="button" className="btn small ghost" onClick={() => { void exportDiagnostics().then((r) => setDiag(r ? `已导出到 ${r}` : '')).catch(() => setDiag('导出没有完成，请再试一次。')) }}><Icon name="download" size={14} />导出诊断</button>
          {diag && <span className="text-[12.5px] text-muted" role="status">{diag}</span>}
        </div>}
      </section>
      <section className="grid gap-2"><h3 className="m-0 text-sm font-semibold">关于和更新</h3><Versions /></section>
    </div>
  )
}

function AdvancedHome() {
  const p = usePrefs()
  return (
    <label className="flex items-center gap-2 text-sm mb-4">
      <input type="checkbox" checked={p.advanced} onChange={(e) => setPrefs({ advanced: e.target.checked })} />
      在工作台显示机器和现场
    </label>
  )
}

const themes: { key: ThemePref; text: string; icon: string }[] = [
  { key: 'system', text: '跟随系统', icon: 'laptop' },
  { key: 'light', text: '浅色', icon: 'sun' },
  { key: 'dark', text: '深色', icon: 'moon' },
]

function Appearance() {
  const theme = useTheme()
  return (
    <div className="grid grid-cols-3 gap-3 max-w-[520px]" role="radiogroup" aria-label="主题">
      {themes.map((t) => (
        <button
          key={t.key}
          role="radio"
          aria-checked={theme === t.key}
          className={`grid gap-2 p-2 rounded-[14px] border-0 text-[13px] font-medium text-left transition-shadow ${
            theme === t.key ? 'bg-panel shadow-[0_0_0_2px_var(--accent)]' : 'bg-panel shadow-soft hover:shadow-[0_0_0_1px_var(--line-strong)]'
          }`}
          onClick={() => setTheme(t.key)}
        >
          {/* A tiny window in that theme. */}
          <span className="relative h-[72px] rounded-[10px] overflow-hidden grid grid-cols-[22%_1fr]" aria-hidden="true">
            {(t.key === 'system' ? ['light', 'dark'] : [t.key]).map((m, i, all) => (
              <span
                key={m}
                className="absolute inset-0 grid grid-cols-[22%_1fr]"
                style={all.length === 2 ? { clipPath: i === 0 ? 'polygon(0 0,100% 0,0 100%)' : 'polygon(100% 0,100% 100%,0 100%)' } : undefined}
              >
                <span style={{ background: m === 'dark' ? '#141414' : '#f3f3f3' }}></span>
                <span className="grid content-start gap-1.5 p-2" style={{ background: m === 'dark' ? '#181818' : '#fcfcfc' }}>
                  <span className="h-2 w-3/5 rounded-full" style={{ background: m === 'dark' ? '#79bff0' : '#2f8ad4' }}></span>
                  <span className="h-2 w-4/5 rounded-full" style={{ background: m === 'dark' ? '#2a2a2a' : '#e8e8e8' }}></span>
                  <span className="h-2 w-2/5 rounded-full" style={{ background: m === 'dark' ? '#2a2a2a' : '#e8e8e8' }}></span>
                </span>
              </span>
            ))}
          </span>
          <span className="flex items-center gap-1.5 px-0.5">
            <Icon name={t.icon} size={14} />{t.text}
            {theme === t.key && <Icon name="check" size={14} stroke={2.4} className="ml-auto text-accent" />}
          </span>
        </button>
      ))}
    </div>
  )
}

export default function SettingsModal({ onLogout }: { onLogout: () => void }) {
  const uiState = useUi()
  const workspace = useDirectWorkspace()
  const tabs = allTabs
  const phone = usePhone()
  const close = () => {
    ui.state.settings = ''
    ui.emit()
  }
  const go = (key: string) => {
    ui.state.settings = key
    ui.emit()
  }

  // Escape (and the phone's edge swipe, through it) reaches settings only when no dialog
  // opened from a settings page is above it: Radix hands it to the topmost layer.
  const onEscape = (e: KeyboardEvent) => {
    e.preventDefault()
    // On a phone a settings page goes back to the list first.
    if (phone && uiState.settings !== 'home') {
      ui.state.settings = 'home'
      ui.emit()
    } else close()
  }

  const path = settingsPath(uiState.settings)
  const current = tabs.find((t) => t.key === path.tab) ?? tabs[0]
  const advanced = advancedPages.filter((a) => a.key !== 'external-mcp' || !!workspace?.external_mcp)
  const page = (key: string) => {
    const list = subs[key]
    const sub = list ? (list.find((x) => x.key === path.sub && path.tab === key) ?? list[0]).key : ''
    const adv = sub === 'advanced' ? (advanced.find((a) => a.key === path.adv) ?? advanced[0]).key : ''
    const body =
      key === 'model' ? (sub === 'usage' ? <Usage onClose={close} /> : sub === 'helpers' ? (workspace?.local_auto_work ? <Helpers /> : <p className="m-0 text-sm text-muted">本机助手只在 Apple Silicon Mac 的桌面版里提供。</p>) : <ModelPage />)
      : key === 'projects' ? <ProjectsPage onClose={close} />
      : key === 'account' ? <AccountPage onLogout={onLogout} />
      : sub === 'memories' ? <Memories onClose={close} />
      : sub === 'schedules' ? <Schedules onClose={close} />
      : sub === 'basic' ? <BasicPage />
      : adv === 'connection' ? (workspace?.supervisor.choices ? <LocalSupervisor /> : <p className="m-0 text-sm text-muted">这个工作区的负责人由管理员设置。</p>)
      : adv === 'personas' ? <Personas onClose={close} />
      : adv === 'system' ? <SystemList />
      : adv === 'external-mcp' ? <ExternalMCPConnections />
      : (
        <div className="grid gap-2 p-3 text-sm max-w-[480px]">
          <h3 className="m-0 text-base font-semibold">{workspace?.hosted_workspace
            ? workspace.cloud_work ? '云工作机已启用' : '未启用云工作机'
            : workspace?.local_sandbox_dispatch || workspace?.local_auto_work ? '本机安全环境' : '未启用本机安全环境'}</h3>
          <p className="m-0 text-muted">{workspace?.hosted_workspace
            ? workspace.cloud_work ? '在任务详情选择并授权云工作机。它运行你提交的资料副本，不连接个人电脑。' : '仍可整理项目资料和待办任务。'
            : workspace?.local_sandbox_dispatch || workspace?.local_auto_work ? '助手在本机的安全环境里工作，成果由你决定是否合并到项目。' : '仍可计划和管理任务，不会在这台电脑上直接运行。'}</p>
        </div>
      )
    return (
      <>
        {list && <Tabs label={`${current.text}分类`} list={list} current={sub} onPick={(k) => go(`${key}:${k}`)} />}
        {sub === 'advanced' && <>
          <AdvancedHome />
          <Tabs label="高级" list={advanced} current={adv} onPick={(k) => go(`general:advanced:${k}`)} />
        </>}
        {/* The page alone in its .embed box: a root Sheet there flattens into the page. */}
        <div className="embed min-w-0"><SheetPageContext.Provider value>{body}</SheetPageContext.Provider></div>
      </>
    )
  }

  if (phone) {
    const open = uiState.settings === 'home' ? undefined : current
    const home = () => {
      ui.state.settings = 'home'
      ui.emit()
    }
    return (
      // Settings are the third tab on a phone: a grouped list that pushes each page in from the right.
      // The tab bar stays on top (Shell), so there is no close button. That is why this one is not
      // modal and stays in place rather than in <body>: on a phone #root is fixed (a stacking context
      // of its own), and anything drawn in <body> would cover the tab bar.
      <Dialog open modal={false} onOpenChange={(open) => { if (!open) close() }}>
      <DialogContent
        portal={false}
        overlay={false}
        aria-modal={undefined}
        aria-label="设置"
        className="fixed inset-0 z-[27] bg-chrome"
        onEscapeKeyDown={onEscape}
        onInteractOutside={(e) => e.preventDefault()}
      >
        <DialogTitle className="sr-only">设置</DialogTitle>
        <div className="absolute inset-0 overflow-y-auto" aria-hidden={open ? true : undefined}>
          <PhoneHeader title="设置" />
          <div className="grid gap-6 px-4 pb-[var(--tabbar-space)]">
            <div className="ios-group flex items-center gap-3.5 p-4">
              <img src="/icon.svg" alt="" width={56} height={56} className="rounded-[16px]" />
              <div className="grid leading-tight min-w-0">
                <strong className="text-[19px] font-semibold">Sous</strong>
                <span className="flex gap-1.5 items-center text-[13px] text-muted mt-1">
                  <span className={`w-2 h-2 rounded-full ${uiState.status === 'online' ? 'bg-ok' : uiState.status === 'offline' ? 'bg-danger' : 'bg-faint'}`}></span>
                  {statusText[uiState.status]}
                </span>
              </div>
            </div>
            {[0].map((g) => (
              <div key={g} className="ios-group">
                {tabs.map((t) => (
                  <button key={t.key} className="ios-row" onClick={() => { ui.state.settings = t.key; ui.emit() }}>
                    <span className="ios-icon" style={{ background: 'var(--tile)' }}><Icon name={t.icon} size={18} stroke={2} /></span>
                    <span className="flex-1 min-w-0 truncate">{t.text}</span>
                    <Icon name="chevron" size={16} className="-rotate-90 text-faint" stroke={2.4} />
                  </button>
                ))}
              </div>
            ))}
          </div>
        </div>
        {/* A page goes over the list, which shows through as an edge swipe pulls the page away. */}
        {open && (
          <div key={open.key} className="absolute inset-0 overflow-y-auto bg-chrome push-in settings-page" data-page>
            <PhoneHeader title={open.text} leading={<BackButton label="返回设置" onClick={home} />} />
            <div className="px-4 pb-[var(--tabbar-space)]">{page(open.key)}</div>
          </div>
        )}
      </DialogContent>
      </Dialog>
    )
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open) close() }}>
      {/* Clicking outside does not close settings: only the close button and Escape do. */}
      <DialogContent
        overlay="backdrop"
        dismissOnOverlay={false}
        onEscapeKeyDown={onEscape}
        onInteractOutside={(e) => e.preventDefault()}
        className="fixed z-[31] inset-0 m-auto w-[min(980px,calc(100vw-48px))] h-[min(700px,calc(100dvh-64px))] bg-page rounded-[16px] shadow-pop overflow-hidden grid grid-cols-[208px_1fr] settings-page rise max-[760px]:m-0 max-[760px]:w-full max-[760px]:h-full max-[760px]:rounded-none max-[760px]:grid-cols-1 max-[760px]:grid-rows-[auto_1fr]"
        aria-label="设置"
      >
        <nav
          className="bg-chrome px-2 pt-3 pb-3 grid content-start gap-px shadow-[inset_-1px_0_0_var(--line)] max-[760px]:flex max-[760px]:flex-nowrap max-[760px]:overflow-x-auto max-[760px]:gap-1 max-[760px]:px-2 max-[760px]:pt-[calc(8px+var(--safe-t))] max-[760px]:pb-2 max-[760px]:shadow-[inset_0_-1px_0_var(--line)] max-[760px]:items-center"
          aria-label="设置分类"
        >
          <DialogTitle className="m-0 px-2.5 pt-1 pb-3 text-[12px] font-semibold text-muted uppercase tracking-wider max-[760px]:hidden">设置</DialogTitle>
          <button className="icon-btn hidden max-[760px]:inline-grid flex-none" aria-label="关闭设置" onClick={close}><Icon name="x" size={17} /></button>
          {tabs.map((t) => {
            const on = current.key === t.key
            return (
              <button
                key={t.key}
                className={`flex gap-2.5 items-center border-0 text-left px-2.5 h-8 rounded-[9px] text-[13px] max-[760px]:flex-none ${
                  on ? 'bg-hover text-ink font-semibold' : 'bg-transparent text-muted hover:bg-hover hover:text-ink'
                }`}
                aria-current={on ? 'page' : undefined}
                onClick={() => {
                  ui.state.settings = t.key
                  ui.emit()
                }}
              >
                <Icon name={t.icon} size={16} className={on ? 'text-accent' : ''} />
                <span className="whitespace-nowrap">{t.text}</span>
              </button>
            )
          })}
        </nav>
        <div className="min-h-0 grid grid-rows-[auto_1fr]">
          <header className="flex items-center gap-2.5 h-[52px] px-6 shadow-[inset_0_-1px_0_var(--line)] max-[760px]:px-4">
            <Icon name={current.icon} size={18} className="text-accent" />
            <h2 className="m-0 text-[15px] font-semibold flex-1">{current.text}</h2>
            <button className="icon-btn max-[760px]:hidden" aria-label="关闭设置" data-tip="关闭（Esc）" data-tip-pos="bottom" onClick={close}><Icon name="x" size={17} /></button>
          </header>
          <div className="overflow-y-auto px-6 pt-5 pb-10 max-[760px]:px-4 max-[760px]:pt-4 max-[760px]:pb-[calc(24px+var(--safe-b))]">
            <div className="max-w-[760px]">
              {page(current.key)}
            </div>
          </div>
        </div>
      </DialogContent>
    </Dialog>
  )
}
