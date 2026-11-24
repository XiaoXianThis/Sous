// Choosing the lead's model: a grid of providers, then key → model list →
// effort → save (design §1.2). The first-run welcome and Settings → 模型 share it.
import { useContext, useEffect, useMemo, useRef, useState } from 'react'
import { api } from '../lib/api'
import { SupervisorBindingContext, useDirectWorkspace } from '../lib/direct-workspace'
import {
  CUSTOM_ID, effortText, kindOf, listModels, loadLocalServers, loadPresets, LOCAL_ID, modelProblem, protocolText, sortModels,
  type LocalServer, type ModelPreset, type ModelProblem,
} from '../lib/onboarding'
import { supervisorModelKinds } from '../lib/reduce'
import type { SupervisorModelKind, SupervisorModelView } from '../lib/types'
import CloudAccount from './CloudAccount'
import Icon from './Icon'

// The "Sous 云" card: device login, then the gateway as the model (CloudAccount).
const CLOUD_ID = 'sous-cloud'
const field = 'grid gap-1.5 min-w-0 text-sm font-medium'
const control = 'min-w-0 w-full rounded-[9px] border border-line-strong bg-page px-3 py-2 text-[16px] font-normal'

type Pick = { id: string; server?: LocalServer }

function Card({ title, detail, icon, on, onClick }: { title: string; detail: string; icon: string; on?: boolean; onClick: () => void }) {
  return (
    <button
      type="button"
      className={`grid gap-1 content-start text-left p-3.5 min-h-[84px] rounded-[14px] border-0 bg-panel transition-shadow ${on ? 'shadow-[0_0_0_2px_var(--accent)]' : 'shadow-soft hover:shadow-[0_0_0_1px_var(--line-strong)]'}`}
      aria-pressed={on}
      onClick={onClick}
    >
      <span className="flex items-center gap-2 text-[14px] font-semibold"><Icon name={icon} size={16} className="text-muted" />{title}</span>
      <span className="text-[12.5px] text-muted leading-snug">{detail}</span>
    </button>
  )
}

/**
 * The provider grid and the form. `onSaved` runs after the model passed the
 * test and was saved; `current` prefills the form in settings.
 */
export default function ModelSetup({ welcome = false, current, onSaved }: { welcome?: boolean; current?: SupervisorModelView; onSaved?: () => void }) {
  const binding = useDirectWorkspace()?.supervisor
  const update = useContext(SupervisorBindingContext)
  const [presets, setPresets] = useState<ModelPreset[] | null>(null)
  const [servers, setServers] = useState<LocalServer[] | null>(null)
  const [loadError, setLoadError] = useState(false)
  const [picked, setPicked] = useState<Pick | null>(null)
  const [protocol, setProtocol] = useState<SupervisorModelKind>('openai-chat')
  const [baseUrl, setBaseUrl] = useState('')
  const [key, setKey] = useState('')
  const [models, setModels] = useState<string[] | null>(null)
  const [listing, setListing] = useState(false)
  const [model, setModel] = useState('')
  const [effort, setEffort] = useState('')
  const [helperModel, setHelperModel] = useState('')
  const [saving, setSaving] = useState(false)
  const [problem, setProblem] = useState<ModelProblem | null>(null)
  const [saved, setSaved] = useState(false)
  const listSeq = useRef(0)

  useEffect(() => {
    let live = true
    loadPresets().then((p) => { if (live) setPresets(p) }, () => { if (live) setLoadError(true) })
    void loadLocalServers().then((s) => { if (live) setServers(s) })
    return () => { live = false }
  }, [])

  const preset = picked && picked.id !== LOCAL_ID && picked.id !== CUSTOM_ID ? presets?.find((p) => p.id === picked.id) : undefined
  const local = picked?.id === LOCAL_ID
  const custom = picked?.id === CUSTOM_ID
  const cloud = picked?.id === CLOUD_ID
  const needsKey = custom ? false : preset ? preset.needs_key : false
  const sameAsSaved = !!current?.configured && current.base_url === baseUrl && current.key_set

  // Settings: start on the saved connection.
  useEffect(() => {
    if (!current?.configured || !presets || picked) return
    const match = presets.find((p) => p.base_url === current.base_url)
    setPicked({ id: match?.id ?? CUSTOM_ID })
    setProtocol(kindOf(current.kind ?? match?.protocol ?? 'openai-chat'))
    setBaseUrl(current.base_url ?? '')
    setModel(current.model ?? '')
    setEffort(current.effort ?? '')
  }, [current, presets, picked])

  function choose(p: Pick) {
    setPicked(p)
    setProblem(null)
    setSaved(false)
    setKey('')
    setModel('')
    setEffort('')
    setModels(null)
    if (p.server) {
      setProtocol('openai-chat')
      setBaseUrl(p.server.base_url)
      setModels(p.server.models)
      setModel(p.server.models[0] ?? '')
    } else if (p.id === CUSTOM_ID) {
      setProtocol('openai-chat')
      setBaseUrl('')
    } else {
      const pr = presets?.find((x) => x.id === p.id)
      setProtocol(kindOf(pr?.protocol ?? 'openai-chat'))
      setBaseUrl(pr?.base_url ?? '')
    }
  }

  // Fetch the model list once there is a key (or none is needed).
  const ready = !!picked && !local && baseUrl.trim() !== '' && (!needsKey || key.trim() !== '' || sameAsSaved)
  useEffect(() => {
    if (!ready) return
    const seq = ++listSeq.current
    const timer = setTimeout(() => {
      setListing(true)
      setProblem(null)
      listModels({ protocol, base_url: baseUrl.trim(), ...(key.trim() && { api_key: key.trim() }), ...(preset && { preset: preset.id }) })
        .then((list) => {
          if (seq !== listSeq.current) return
          setModels(list)
          if (list?.length) setModel((m) => (m && list.includes(m) ? m : sortModels(list, preset?.recommended)[0].id))
        })
        .catch((e) => { if (seq === listSeq.current) { setModels(null); setProblem(modelProblem(e, preset)) } })
        .finally(() => { if (seq === listSeq.current) setListing(false) })
    }, 450)
    return () => clearTimeout(timer)
  }, [ready, protocol, baseUrl, key, preset])

  const sorted = useMemo(() => (models ? sortModels(models, preset?.recommended) : []), [models, preset])
  const efforts = preset?.efforts ?? []
  const managed = !!binding?.choices && binding.generation !== undefined
  const canSave = managed && !!picked && !saving && model.trim() !== '' && baseUrl.trim() !== '' && (!needsKey || key.trim() !== '' || sameAsSaved)

  async function save() {
    if (!canSave || binding?.generation === undefined) return
    setSaving(true)
    setProblem(null)
    try {
      const r = await api.applySupervisorModel({
        generation: binding.generation,
        kind: protocol,
        model: model.trim(),
        base_url: baseUrl.trim(),
        ...(effort && { effort }),
        ...(key.trim() && { api_key: key.trim() }),
        ...(helperModel.trim() && { helper_model: helperModel.trim() }),
      })
      setSaved(true)
      setKey('')
      update(r.supervisor)
      onSaved?.()
    } catch (e) {
      setProblem(modelProblem(e, preset ?? (local ? { local: true } : undefined)))
      if ((e as { code?: string }).code === 'binding_stale') {
        try { update((await api.capabilities()).supervisor) } catch { /* the message says to retry */ }
      }
    } finally {
      setSaving(false)
    }
  }

  if (!managed && !welcome) {
    return <p className="m-0 text-sm text-muted">这个工作区的模型由管理员设置。</p>
  }

  const grid = (
    <div className="grid grid-cols-[repeat(auto-fill,minmax(180px,1fr))] gap-3" role="group" aria-label="模型服务">
      {presets?.map((p) => (
        <Card key={p.id} title={p.name} icon={p.local ? 'laptop' : 'globe'} on={picked?.id === p.id}
          detail={p.needs_key ? '粘贴密钥即可' : '不需要密钥'} onClick={() => choose({ id: p.id })} />
      ))}
      <Card title="本机模型" icon="laptop" on={local}
        detail={servers === null ? '正在查找本机模型…' : servers.length ? servers.map((s) => s.name).join('、') : '没有找到 Ollama 或 LM Studio'}
        onClick={() => choose({ id: LOCAL_ID, server: servers?.[0] })} />
      <Card title="自定义" icon="settings" on={custom} detail="自己填地址和模型" onClick={() => choose({ id: CUSTOM_ID })} />
      {managed && <Card title="Sous 云" icon="sparkles" on={cloud} detail="登录即用，赠送额度" onClick={() => choose({ id: CLOUD_ID })} />}
    </div>
  )

  return (
    <div className="grid gap-5 min-w-0">
      {loadError ? <p className="m-0 text-sm text-danger" role="alert">读取模型服务列表失败。请检查 Sous 是否在运行后重试。</p>
        : !presets ? <p className="m-0 text-sm text-muted" role="status">正在读取模型服务…</p> : grid}
      {cloud && <CloudAccount mode="model" onModelApplied={onSaved} />}
      {picked && !cloud && (
        <form className="card p-4 grid gap-3 max-w-[560px]" aria-label="选择模型" onSubmit={(e) => { e.preventDefault(); void save() }}>
          {local && (servers?.length ? (
            <label className={field}>本机服务
              <select className={control} value={picked.server?.id ?? ''} onChange={(e) => choose({ id: LOCAL_ID, server: servers.find((s) => s.id === e.target.value) })}>
                {servers.map((s) => <option key={s.id} value={s.id}>{s.name} · {s.base_url}</option>)}
              </select>
            </label>
          ) : <p className="m-0 text-sm text-muted">没有找到本机模型。请先打开 Ollama（端口 11434）或 LM Studio（端口 1234）并下载一个模型，然后重新打开这一页。</p>)}
          {custom && <>
            <label className={field}>接口类型
              <select className={control} value={protocol} onChange={(e) => setProtocol(e.target.value as SupervisorModelKind)}>
                {supervisorModelKinds.map((k) => <option key={k} value={k}>{protocolText[k]}</option>)}
              </select>
            </label>
            <label className={field}>地址
              <input className={control} type="url" value={baseUrl} placeholder="https://example.com/v1" autoComplete="off" spellCheck={false} onChange={(e) => setBaseUrl(e.target.value)} />
            </label>
          </>}
          {(needsKey || custom) && (
            <label className={field}>{custom ? '密钥（可选）' : '密钥'}
              <input className={control} type="password" value={key} autoComplete="new-password" spellCheck={false}
                placeholder={sameAsSaved ? '已保存，留空不变' : '粘贴密钥'} onChange={(e) => setKey(e.target.value)} />
            </label>
          )}
          {preset?.key_url && needsKey && (
            <a className="link text-[13px] justify-self-start" href={preset.key_url} target="_blank" rel="noreferrer">还没有密钥？到 {preset.name} 控制台创建</a>
          )}
          {(local ? !!servers?.length : true) && (
            <label className={field}>模型
              {models && sorted.length ? (
                <select className={control} value={model} onChange={(e) => setModel(e.target.value)}>
                  {sorted.map((m) => <option key={m.id} value={m.id}>{m.recommended ? `${m.id}（推荐）` : m.id}</option>)}
                </select>
              ) : (
                <input className={control} value={model} autoComplete="off" spellCheck={false}
                  placeholder={listing ? '正在读取模型列表…' : ready || custom ? '填写模型名' : '先粘贴密钥，会自动列出模型'}
                  onChange={(e) => setModel(e.target.value)} />
              )}
            </label>
          )}
          {listing && <p className="m-0 text-[13px] text-muted" role="status">正在读取模型列表…</p>}
          {efforts.length > 0 && (
            <label className={field}>推理强度
              <select className={control} value={effort} onChange={(e) => setEffort(e.target.value)}>
                <option value="">默认</option>
                {efforts.map((x) => <option key={x} value={x}>{effortText[x] ?? x}</option>)}
              </select>
            </label>
          )}
          {!welcome && (
            <details className="text-[13px] text-muted">
              <summary className="cursor-pointer">高级：给助手单独选模型</summary>
              <label className={`${field} mt-2 text-ink`}>助手模型（留空和负责人相同）
                {sorted.length ? (
                  <select className={control} value={helperModel} onChange={(e) => setHelperModel(e.target.value)}>
                    <option value="">和负责人相同</option>
                    {sorted.map((m) => <option key={m.id} value={m.id}>{m.id}</option>)}
                  </select>
                ) : <input className={control} value={helperModel} autoComplete="off" spellCheck={false} onChange={(e) => setHelperModel(e.target.value)} />}
              </label>
            </details>
          )}
          <p className="m-0 text-[12.5px] text-muted leading-relaxed">保存前会用一段测试文字试连一次。你的对话和所选项目的内容会发给这个服务。</p>
          {problem && (
            <p className="m-0 text-sm text-danger" role="alert">
              {problem.text}
              {problem.link && <> <a className="link" href={problem.link.href} target="_blank" rel="noreferrer">{problem.link.text}</a></>}
            </p>
          )}
          {saved && !problem && <p className="m-0 text-sm text-muted" role="status">已保存，测试通过。</p>}
          {!managed && <p className="m-0 text-sm text-muted">这个工作区的模型由管理员设置。</p>}
          <button type="submit" className="btn justify-self-start" disabled={!canSave}>
            {saving ? '正在测试…' : welcome ? '开始' : '保存'}
          </button>
        </form>
      )}
    </div>
  )
}
