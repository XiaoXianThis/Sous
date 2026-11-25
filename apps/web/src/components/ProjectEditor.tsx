import { useState } from 'react'
import { api } from '../lib/api'
import { go, loadOverview, useWb } from '../lib/app'
import { canPickProject, pickProject } from '../lib/desktop-bridge'
import { modeText } from '../lib/tasks'
import type { Project } from '../lib/types'
import { BotDialog } from './BotDialogs'

export default function ProjectEditor({ onClose, onCreated }: { onClose: () => void; onCreated?: (id: string) => void }) {
  const { data } = useWb()
  const [name, setName] = useState('')
  const [repo, setRepo] = useState('')
  const [notes, setNotes] = useState('')
  const [persona, setPersona] = useState('')
  const [mode, setMode] = useState<Project['default_mode']>('')
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  async function run(create: () => Promise<string | undefined>) {
    setBusy(true); setError('')
    try {
      const id = await create()
      if (!id) return
      await loadOverview()
      onClose()
      if (onCreated) onCreated(id)
      else go({ view: 'project', id })
    } catch (e) { setError((e as Error).message) }
    finally { setBusy(false) }
  }
  return <BotDialog title="登记项目" icon="plus" onClose={onClose} foot={<>
    {canPickProject() && <button className="bc-btn" type="button" disabled={busy} onClick={() => void run(async () => (await pickProject())?.projectId)}>选择本机文件夹</button>}
    <button className="bc-btn bc-primary ml-auto" type="submit" form="new-project" disabled={busy || !name.trim()}>保存</button>
  </>}>
    <div className="bc-body"><form id="new-project" className="bc-form-grid" onSubmit={(e) => {
      e.preventDefault()
      if (!busy && name.trim()) void run(async () => (await api.createProject({ name, repo_url: repo, notes, default_persona: persona, default_mode: mode })).id)
    }}>
      <label>名字<input className="bc-field" required value={name} onChange={(e) => setName(e.target.value)} /></label>
      <label>仓库地址<input className="bc-field" value={repo} onChange={(e) => setRepo(e.target.value)} /></label>
      <small className="bc-fine">只保存项目资料，不会读取或创建本机仓库。</small>
      <label>项目说明（会写进 agent 的提示）<textarea className="bc-field" value={notes} onChange={(e) => setNotes(e.target.value)} /></label>
      <label>默认预设<select className="bc-field" value={persona} onChange={(e) => setPersona(e.target.value)}><option value="">不指定</option>{(data?.personas ?? []).map((p) => <option key={p.id} value={p.id}>{p.name}</option>)}</select></label>
      <label>权限模式<select className="bc-field" value={mode} onChange={(e) => setMode(e.target.value as Project['default_mode'])}><option value="">按全局默认</option>{Object.entries(modeText).map(([key, text]) => <option key={key} value={key}>{text}</option>)}</select></label>
      {error && <p className="bc-fine" role="alert">{error}</p>}
    </form></div>
  </BotDialog>
}
