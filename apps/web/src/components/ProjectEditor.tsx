import { useState } from 'react'
import { api } from '../lib/api'
import { go, loadOverview, useWb } from '../lib/app'
import { setArchived } from '../lib/projects'
import { modeText } from '../lib/tasks'
import { isArchived } from '../lib/workbench'
import type { Project } from '../lib/types'
import Sheet from './Sheet'

export default function ProjectEditor({ project = null, onClose }: {
  project?: Project | null
  onClose: () => void
}) {
  const wb = useWb()
  const isNew = !project
  const [name, setName] = useState(project?.name ?? '')
  const [repo, setRepo] = useState(project?.repo_url ?? '')
  const [notes, setNotes] = useState(project?.notes ?? '')
  const [persona, setPersona] = useState(project?.default_persona ?? '')
  const [mode, setMode] = useState<string>(project?.default_mode ?? '')
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)

  const personas = wb.data?.personas ?? []

  async function save() {
    setBusy(true)
    setError('')
    try {
      const body: Partial<Project> = {
        name, repo_url: repo, notes, default_persona: persona, default_mode: mode as Project['default_mode'],
      }
      const p = isNew ? await api.createProject(body) : await api.updateProject(project!.id, body)
      await loadOverview()
      onClose()
      if (isNew) go({ view: 'project', id: p.id })
    } catch (e) {
      setError((e as Error).message)
    } finally {
      setBusy(false)
    }
  }

  async function remove() {
    if (!project || !confirm(`删除项目“${project.name}”？机器上的代码不会被删除。`)) return
    try {
      await api.deleteProject(project.id)
      await loadOverview()
      onClose()
      go({ view: 'projects', id: '' })
    } catch (e) {
      setError((e as Error).message)
    }
  }

  return (
    <Sheet title={isNew ? '登记项目' : `项目设置 · ${project?.name}`} onClose={onClose} wide>
      <form className="grid gap-2.5" onSubmit={(e) => { e.preventDefault(); void save() }}>
        <div className="grid grid-cols-[repeat(auto-fit,minmax(200px,1fr))] gap-2.5">
          <label className="grid gap-1 text-[13px] text-muted">
            名字
            <input
              className="border border-line bg-page rounded-[10px] px-2.5 py-1.5 text-ink min-w-0"
              value={name}
              onChange={(e) => setName(e.currentTarget.value)}
              required
            />
          </label>
          <label className="grid gap-1 text-[13px] text-muted">
            仓库地址
            <input
              className="border border-line bg-page rounded-[10px] px-2.5 py-1.5 text-ink min-w-0"
              value={repo}
              onChange={(e) => setRepo(e.currentTarget.value)}
              placeholder="https://github.com/you/app"
            />
          </label>
        </div>
        <p className="m-0 text-[12px] text-muted">只保存项目资料，不会读取或创建本机仓库。</p>
        <label className="grid gap-1 text-[13px] text-muted">
          项目说明（会写进 agent 的提示）
          <textarea
            className="border border-line bg-page rounded-[10px] px-2.5 py-1.5 text-ink min-w-0"
            rows={2}
            value={notes}
            onChange={(e) => setNotes(e.currentTarget.value)}
          ></textarea>
        </label>
        <div className="grid grid-cols-[repeat(auto-fit,minmax(200px,1fr))] gap-2.5">
          <label className="grid gap-1 text-[13px] text-muted">
            默认预设
            <select
              className="border border-line bg-page rounded-[10px] px-2.5 py-1.5 text-ink min-w-0"
              value={persona}
              onChange={(e) => setPersona(e.currentTarget.value)}
            >
              <option value="">不指定</option>
              {personas.map((p) => <option key={p.id} value={p.id}>{p.glyph} {p.name}</option>)}
            </select>
          </label>
          <label className="grid gap-1 text-[13px] text-muted">
            权限模式
            <select
              className="border border-line bg-page rounded-[10px] px-2.5 py-1.5 text-ink min-w-0"
              value={mode}
              onChange={(e) => setMode(e.currentTarget.value)}
            >
              <option value="">按全局默认</option>
              {Object.entries(modeText).map(([k, v]) => <option key={k} value={k}>{v}</option>)}
            </select>
          </label>
        </div>

        {error && <p className="m-0 text-danger text-[13px]" role="alert">{error}</p>}
        <div className="flex gap-3.5 items-center">
          <button className="btn small px-4" type="submit" disabled={busy || !name.trim()}>保存</button>
          {!isNew && project && project.id !== 'misc' && (
            <button type="button" className="link" onClick={() => void setArchived(project, !isArchived(project)).then(onClose)}>
              {isArchived(project) ? '激活项目' : '归档项目'}
            </button>
          )}
          {!isNew && project?.id !== 'misc' && <button type="button" className="link danger" onClick={() => void remove()}>删除项目</button>}
        </div>
      </form>
    </Sheet>
  )
}
