import { useId } from 'react'
import { useDirectWorkspace } from '../lib/direct-workspace'
import { supervisorModelKinds } from '../lib/reduce'
import { useSupervisorModelForm, useSupervisorSettings, type ManagedSupervisorBinding } from '../lib/supervisor-settings'
import type { SupervisorChoice, SupervisorModelKind, SupervisorModelUpdate, SupervisorModelView } from '../lib/types'

const choices: Record<SupervisorChoice, { label: string; detail: string }> = {
  none: { label: '不使用主管', detail: '只在工作区内保存对话、记忆、项目和任务，不向任何模型发送消息。' },
  lead: { label: 'Sous 负责人', detail: '默认。常驻在本机，管理所有项目并安排助手干活。' },
  acp: { label: 'Sous ACP 主管', detail: '独立进程，通过受限工具读取记忆、查询项目和登记任务草稿。不提供宿主文件访问或命令执行工具。' },
}

const modelKinds: Record<SupervisorModelKind, string> = {
  'openai-chat': 'OpenAI Chat Completions',
  'openai-responses': 'OpenAI Responses',
  'anthropic-messages': 'Anthropic Messages',
}
const field = 'grid gap-1.5 min-w-0 text-sm font-medium'
const control = 'min-w-0 w-full rounded-[9px] border border-line-strong bg-page px-3 py-2 text-[16px] font-normal'

function SupervisorModelForm({ view, generation, busy, saving, enableACP, save, clearFeedback }: {
  view: SupervisorModelView
  generation: number
  busy: boolean
  saving: boolean
  enableACP: boolean
  save: (update: SupervisorModelUpdate) => void
  clearFeedback: () => void
}) {
  const { draft, keepKey, canClearKey, edit, submit } = useSupervisorModelForm(view, generation, save, clearFeedback)
  const keyHint = useId()
  const endpointHint = useId()
  return <form onSubmit={submit} aria-label="主管模型" className="card p-4">
    <fieldset disabled={busy} className="m-0 p-0 border-0 min-w-0 grid gap-3">
      <legend className="p-0 mb-2 font-semibold text-sm">主管模型</legend>
      <p className="m-0 text-[13px] leading-relaxed text-muted">主管在本机运行，直接连接你配置的模型服务，不经过 Sous 云端。</p>
      <label className={field}>接口类型
        <select className={control} value={draft.kind} onChange={e => edit({ field: 'kind', value: e.target.value as SupervisorModelKind })}>
          {supervisorModelKinds.map(kind => <option key={kind} value={kind}>{modelKinds[kind]}</option>)}
        </select>
      </label>
      <label className={field}>Base URL
        <input className={control} type="url" required value={draft.base_url} autoComplete="off" spellCheck={false}
          placeholder="http://127.0.0.1:11434/v1" aria-describedby={endpointHint}
          onChange={e => edit({ field: 'base_url', value: e.target.value })} />
      </label>
      <p id={endpointHint} className="m-0 text-[13px] leading-relaxed text-muted">本机回环地址可用 HTTP，其他地址须用 HTTPS。启用后，所需的对话和工作区信息可能发送给该服务，请只填写你信任的地址。</p>
      <label className={field}>模型 ID
        <input className={control} required value={draft.model} autoComplete="off" spellCheck={false}
          onChange={e => edit({ field: 'model', value: e.target.value })} />
      </label>
      <label className={field}>API 密钥
        <input className={control} type="password" autoComplete="new-password" aria-describedby={keyHint}
          value={draft.api_key} disabled={draft.clearKey} onChange={e => edit({ field: 'api_key', value: e.target.value })} />
      </label>
      <p id={keyHint} className="m-0 text-[13px] text-muted leading-relaxed">{draft.clearKey ? '测试通过后会清除现有密钥。'
        : keepKey ? '密钥已保存，不会显示。留空保留现有密钥。'
        : view.key_set ? '之前保存的密钥不会用于新的连接。如需认证，请填写新密钥。' : '仅在模型服务需要认证时填写。保存后不会显示密钥。'}</p>
      {canClearKey && <label className="flex items-center gap-2 text-sm">
        <input type="checkbox" checked={draft.clearKey} onChange={e => edit({ field: 'clearKey', value: e.target.checked })} />清除已保存的密钥
      </label>}
      <details className="text-[13px] text-muted">
        <summary className="cursor-pointer">高级设置</summary>
        <label className={`${field} mt-2 text-ink`}>推理强度（可选）
          <input className={control} value={draft.effort} placeholder="按模型服务要求填写" autoComplete="off" spellCheck={false}
            onChange={e => edit({ field: 'effort', value: e.target.value })} />
        </label>
      </details>
      <p className="m-0 text-[13px] text-muted leading-relaxed">连接测试只发送合成文本；测试通过后才保存并应用。</p>
      <button type="submit" className="btn justify-self-start" disabled={busy || !draft.model.trim() || !draft.base_url.trim()}>
        {saving ? '正在测试…' : enableACP ? '保存、测试并启用 ACP' : '保存并测试'}
      </button>
    </fieldset>
  </form>
}

function ManagedSupervisor({ binding }: { binding: ManagedSupervisorBinding }) {
  const { choice, select, pending, feedback, reconnect, profile, profileRevision, loadFailed, reload, applyBinding, applyModel, clearFeedback } = useSupervisorSettings(binding)
  const busy = !!pending
  const profileAction = choice === 'acp' && (profile?.configured || binding.notice)
  const activeLabel = choices[binding.selection].label

  return <section className="grid gap-3 max-w-[560px] px-3 py-2" aria-label="本机主管绑定">
    <div>
      <h3 className="m-0 text-base font-semibold">本机主管</h3>
      <p className="m-0 mt-1 text-sm text-muted">当前：{activeLabel}{binding.state === 'unconfigured' ? ' · 尚未配置模型' : ''}。切换不会重启工作区。仍未回复的消息会交给新主管。</p>
    </div>
    {binding.notice && <p className="m-0 text-sm text-danger" role="status">{binding.notice}</p>}
    <fieldset disabled={busy} className="m-0 p-0 border-0 min-w-0 grid gap-1.5">
      <legend className="sr-only">选择本机主管</legend>
      {binding.choices.map(id => <label key={id} className={`grid grid-cols-[auto_1fr] gap-2 items-start rounded-xl px-3 py-2 cursor-pointer ${choice === id ? 'bg-sunken' : 'hover:bg-sunken/50'}`}>
        <input className="mt-1" type="radio" name="local-supervisor" checked={choice === id} onChange={() => select(id)} />
        <span className="grid gap-0.5"><strong className="text-sm">{choices[id].label}</strong><span className="text-[13px] leading-relaxed text-muted">{choices[id].detail}</span></span>
      </label>)}
    </fieldset>
    {choice === 'acp' && (profile ? <>
      {profile.notice && profile.notice !== binding.notice && <p className="m-0 text-sm text-muted" role="status">{profile.notice}</p>}
      <SupervisorModelForm key={`${binding.generation}:${profileRevision}`} view={profile} generation={binding.generation}
        busy={busy} saving={pending === 'model'} enableACP={binding.selection !== 'acp'} save={applyModel} clearFeedback={clearFeedback} />
    </> : loadFailed ? <div className="flex items-center flex-wrap gap-2 text-sm">
      <p className="m-0 text-danger" role="alert">无法读取主管模型配置。</p>
      <button type="button" className="link accent" onClick={reload}>重试读取</button>
    </div> : <p className="m-0 text-sm text-muted" role="status">正在读取模型配置…</p>)}
    {feedback && <p className={`m-0 text-sm ${feedback.kind === 'error' ? 'text-danger' : 'text-muted'}`} role={feedback.kind === 'error' ? 'alert' : 'status'}>{feedback.text}</p>}
    {profileAction && <p className="m-0 text-[13px] text-muted leading-relaxed">也可以直接应用 Sous 数据目录中 <code>supervisor.yaml</code> 的配置。若文件指向远程模型，工作区信息可能发送给该服务。</p>}
    {choice === 'lead' && <p className="m-0 text-[13px] text-muted leading-relaxed">使用「设置 → 模型」里选好的模型。还没选模型时，请先去那里选一个。</p>}
    {(choice === 'none' || choice === 'lead' || profileAction) && <button type="button" className={`btn justify-self-start${profileAction ? ' ghost' : ''}`}
      disabled={busy || (choice === binding.selection && !binding.notice && !reconnect)} onClick={applyBinding}>
      {pending === 'binding' ? '正在验证…' : reconnect ? '重新连接 ACP' : '应用主管选择'}
    </button>}
  </section>
}

export default function LocalSupervisor() {
  const binding = useDirectWorkspace()?.supervisor
  if (!binding?.choices || binding.generation === undefined || !binding.selection) return null
  return <ManagedSupervisor binding={{ ...binding, choices: binding.choices, generation: binding.generation, selection: binding.selection }} />
}
