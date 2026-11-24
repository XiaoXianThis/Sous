// Sous 云 (decision 0035): device login, the account's weekly quota, the
// "Sous 云" model and per-project inbox addresses. Every call goes to the
// local Hub (/api/v1/cloud…); the Hub talks to the cloud and keeps the
// device token, which never reaches this page.
import { useContext, useEffect, useState } from 'react'
import { request } from '../lib/api'
import { useWb } from '../lib/app'
import { SupervisorBindingContext, useDirectWorkspace } from '../lib/direct-workspace'
import type { SupervisorBinding } from '../lib/types'
import Icon from './Icon'
import { CopyButton } from './Markdown'

export interface CloudInbox { id: string; project_id: string; webhook_url: string; email?: string; created_at: string }
export interface CloudPending { server: string; user_code: string; verification_uri: string; verification_uri_complete: string; expires_at: string; error?: string }
export interface CloudStatus {
  link: {
    linked: boolean; server?: string; default_server?: string; email?: string; pending?: CloudPending
    inboxes: CloudInbox[]; last_sync?: string; last_error?: string; imported: number
  }
  account?: { email: string; device_name: string; models: string[]; inbox_mail: boolean; quota: { limit: number; used: number; resets_at: string } }
  account_error?: string
  model_active?: boolean
}

const loadCloud = () => request<CloudStatus>('GET', '/api/v1/cloud')

/** Plain-language quota line; a negative limit means unlimited. */
export function quotaText(q: { limit: number; used: number; resets_at: string }): string {
  const fmt = (n: number) => (n >= 10000 ? `${Math.round(n / 1000) / 10} 万` : String(n))
  const reset = new Date(q.resets_at)
  const when = Number.isNaN(reset.getTime()) ? '' : `，${reset.getMonth() + 1} 月 ${reset.getDate()} 日重置`
  if (q.limit < 0) return `本周已用 ${fmt(q.used)} tokens（不限量）`
  const left = Math.max(0, q.limit - q.used)
  return left === 0 ? `本周额度已用完${when}` : `本周还剩 ${fmt(left)} / ${fmt(q.limit)} tokens${when}`
}

/**
 * `mode="model"` is the compact form used by the model picker: log in, then
 * switch the lead to the gateway. The full form lives in Settings → 账号与设备.
 */
export default function CloudAccount({ mode = 'full', onModelApplied }: { mode?: 'full' | 'model'; onModelApplied?: () => void }) {
  const binding = useDirectWorkspace()?.supervisor
  const updateBinding = useContext(SupervisorBindingContext)
  const wb = useWb()
  const [st, setSt] = useState<CloudStatus | null>(null)
  const [error, setError] = useState('')
  const [busy, setBusy] = useState('')
  const [server, setServer] = useState('')
  const [project, setProject] = useState('')

  async function refresh() {
    try {
      const s = await loadCloud()
      setSt(s)
      setServer((cur) => cur || s.link.server || s.link.default_server || '')
    } catch (e) { setError((e as Error).message) }
  }
  useEffect(() => { void refresh() }, [])
  const pending = st?.link.pending && !st.link.pending.error ? st.link.pending : undefined
  // While a login waits for the browser, the Hub polls the cloud; follow it.
  useEffect(() => {
    if (!pending) return
    const t = setInterval(() => { void refresh() }, 2500)
    return () => clearInterval(t)
  }, [pending?.user_code])

  async function act(name: string, f: () => Promise<unknown>) {
    setBusy(name)
    setError('')
    try { await f(); await refresh() } catch (e) { setError((e as Error).message) } finally { setBusy('') }
  }
  const login = () => act('login', () => request('POST', '/api/v1/cloud/login', { server: server.trim() }))
  const cancel = () => act('cancel', () => request('DELETE', '/api/v1/cloud/login'))
  const logout = () => act('logout', () => request('POST', '/api/v1/cloud/logout', {}))
  const sync = () => act('sync', () => request('POST', '/api/v1/cloud/sync', {}))
  const useModel = () => act('model', async () => {
    if (binding?.generation === undefined) throw new Error('这个工作区的模型由管理员设置')
    const r = await request<{ supervisor: SupervisorBinding }>('POST', '/api/v1/cloud/model', { generation: binding.generation })
    updateBinding(r.supervisor)
    onModelApplied?.()
  })
  const addInbox = () => act('inbox', () => request('POST', '/api/v1/cloud/inboxes', { project_id: project }))
  const removeInbox = (id: string) => act('inbox-' + id, () => request('DELETE', `/api/v1/cloud/inboxes/${encodeURIComponent(id)}`))

  if (!st) return <p className="m-0 text-sm text-muted" role="status">{error || '正在读取 Sous 云状态…'}</p>
  const { link, account } = st
  const projects = wb.data?.projects ?? []
  const projectName = (id: string) => projects.find((p) => p.id === id)?.name ?? id

  const loginForm = (
    <div className="grid gap-3">
      {pending ? (
        <div className="grid gap-2" role="status">
          <p className="m-0 text-sm">在浏览器里登录并核对这个登录码：</p>
          <strong className="text-[26px] tracking-[0.12em] font-mono selectable">{pending.user_code}</strong>
          <div className="flex flex-wrap gap-2">
            <a className="btn small" href={pending.verification_uri_complete} target="_blank" rel="noreferrer"><Icon name="external" size={14} />在浏览器中打开</a>
            <button type="button" className="btn small ghost" onClick={cancel} disabled={!!busy}>取消</button>
          </div>
          <p className="m-0 text-[12.5px] text-muted">确认后这里会自动完成登录。登录码 10 分钟内有效。</p>
        </div>
      ) : (
        <>
          {link.pending?.error && <p className="m-0 text-sm text-danger" role="alert">{link.pending.error}</p>}
          {(!link.default_server || mode === 'full') && (
            <label className="grid gap-1.5 text-sm font-medium">{link.default_server ? '服务器（自建时修改）' : 'Sous 云服务器地址'}
              <input className="min-w-0 w-full rounded-[9px] border border-line-strong bg-page px-3 py-2 text-[16px] font-normal" type="url" value={server}
                placeholder="https://cloud.example.com" autoComplete="off" spellCheck={false} onChange={(e) => setServer(e.target.value)} />
            </label>
          )}
          <button type="button" className="btn justify-self-start" onClick={login} disabled={!!busy || server.trim() === ''}>
            {busy === 'login' ? '正在连接…' : '登录 Sous 云'}
          </button>
        </>
      )}
    </div>
  )

  const modelRow = account && (
    st.model_active
      ? <p className="m-0 text-sm text-muted"><Icon name="check" size={14} className="inline -mt-0.5" /> 负责人和助手正在使用 Sous 云的模型。</p>
      : <div className="grid gap-1.5">
          <button type="button" className="btn justify-self-start" onClick={useModel} disabled={!!busy || !account.models.length || binding?.generation === undefined}>
            {busy === 'model' ? '正在测试…' : '使用 Sous 云的模型'}
          </button>
          <p className="m-0 text-[12.5px] text-muted">不用填密钥。你的对话和所选项目的内容会发给 Sous 云的模型服务。{account.models.length ? '' : ' Sous 云暂未开放模型服务。'}</p>
        </div>
  )

  if (mode === 'model') {
    return (
      <div className="card p-4 grid gap-3 max-w-[560px]" aria-label="Sous 云">
        {!link.linked ? <>
          <p className="m-0 text-sm text-muted">登录 Sous 云后使用赠送的额度，不用自己申请密钥。</p>
          {loginForm}
        </> : <>
          <p className="m-0 text-sm">已登录 <strong>{link.email}</strong>{account && <span className="text-muted"> · {quotaText(account.quota)}</span>}</p>
          {st.account_error && <p className="m-0 text-sm text-danger" role="alert">{st.account_error}</p>}
          {modelRow}
        </>}
        {error && <p className="m-0 text-sm text-danger" role="alert">{error}</p>}
      </div>
    )
  }

  return (
    <section className="grid gap-3" aria-label="Sous 云">
      <h3 className="m-0 text-sm font-semibold">Sous 云</h3>
      {!link.linked ? <>
        <p className="m-0 text-sm text-muted">登录后可以用 Sous 云的模型额度，并给项目开收件邮箱和 Webhook 地址：电脑关机时外部消息加密暂存在云端，电脑上线后再交给负责人。</p>
        {loginForm}
      </> : <>
        <div className="card p-4 grid gap-2">
          <p className="m-0 text-sm">已登录 <strong>{link.email}</strong></p>
          {account && <p className="m-0 text-[13px] text-muted">{account.device_name} · {quotaText(account.quota)}</p>}
          {st.account_error && <p className="m-0 text-sm text-danger" role="alert">{st.account_error}</p>}
          {modelRow}
          <div className="flex flex-wrap gap-2 pt-1">
            <a className="btn small ghost" href={`${link.server}/account`} target="_blank" rel="noreferrer"><Icon name="external" size={14} />管理账号和设备</a>
            <button type="button" className="btn small ghost hover:!text-danger" onClick={logout} disabled={!!busy}><Icon name="logout" size={14} />退出 Sous 云</button>
          </div>
        </div>
        <section className="grid gap-2" aria-label="项目收件地址">
          <h4 className="m-0 text-[13px] font-semibold">项目收件地址</h4>
          <p className="m-0 text-[12.5px] text-muted">发到这些地址的内容只有这台电脑能解密，收到后作为线索交给项目。地址等同于投递权限，只给信任的服务。</p>
          {link.inboxes.map((ib) => (
            <div key={ib.id} className="card p-3 grid gap-1 text-[13px]">
              <div className="flex items-center gap-2"><strong className="min-w-0 overflow-hidden text-ellipsis">{projectName(ib.project_id)}</strong>
                <button type="button" className="icon-btn ml-auto" aria-label="删除收件地址" data-tip="删除收件地址" onClick={() => removeInbox(ib.id)} disabled={!!busy}><Icon name="trash" size={14} /></button>
              </div>
              <div className="flex items-center gap-1 min-w-0"><span className="text-muted flex-none">Webhook</span><code className="min-w-0 overflow-hidden text-ellipsis selectable">{ib.webhook_url}</code><CopyButton text={ib.webhook_url} label="复制 Webhook 地址" /></div>
              {ib.email && <div className="flex items-center gap-1 min-w-0"><span className="text-muted flex-none">邮箱</span><code className="min-w-0 overflow-hidden text-ellipsis selectable">{ib.email}</code><CopyButton text={ib.email} label="复制收件邮箱" /></div>}
            </div>
          ))}
          <div className="flex flex-wrap gap-2 items-center">
            <select className="rounded-[9px] border border-line-strong bg-page px-3 py-2 text-[14px]" value={project} onChange={(e) => setProject(e.target.value)} aria-label="项目">
              <option value="">选择项目…</option>
              {projects.map((p) => <option key={p.id} value={p.id}>{p.name}</option>)}
            </select>
            <button type="button" className="btn small" onClick={addInbox} disabled={!!busy || !project}><Icon name="plus" size={14} />新建收件地址</button>
            <button type="button" className="btn small ghost" onClick={sync} disabled={!!busy}><Icon name="refresh" size={14} />{busy === 'sync' ? '正在收取…' : '立即收取'}</button>
          </div>
          <p className="m-0 text-[12.5px] text-muted">
            {link.last_sync ? `上次收取 ${new Date(link.last_sync).toLocaleTimeString()}，本次运行已收到 ${link.imported} 条。` : '电脑开着时每分钟自动收取一次。'}
            {link.last_error && <span className="text-danger"> {link.last_error}</span>}
          </p>
        </section>
      </>}
      <p className="m-0 text-[12.5px] text-muted">手机访问本机工作区暂不支持。</p>
      {error && <p className="m-0 text-sm text-danger" role="alert">{error}</p>}
    </section>
  )
}
