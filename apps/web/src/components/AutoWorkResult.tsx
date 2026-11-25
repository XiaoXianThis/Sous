import { useEffect, useState } from 'react'
import { autoFile, autoLog, autoTask, type AutoFile, type AutoPreview, type AutoWork } from '../lib/auto-work'

const names: Record<AutoWork['state'], string> = { queued: '排队中', running: '进行中', done: '已完成', blocked: '受阻', failed: '失败', interrupted: '已中断' }
const changeNames = { added: '新增', modified: '修改', removed: '删除' }

export function useAutoWork(id: string, enabled: boolean, revision: number | string) {
  const [value, setValue] = useState<{ id: string; work: AutoWork | null }>()
  const [error, setError] = useState('')
  useEffect(() => {
    if (!enabled) return
    let live = true
    autoTask(id).then(v => {
      if (live) { setValue({ id, work: v.work }); setError('') }
    }).catch(() => { if (live) setError('无法读取执行记录。') })
    return () => { live = false }
  }, [id, enabled, revision])
  return { work: value?.id === id ? value.work : null, pending: enabled && value?.id !== id, error: enabled ? error : '' }
}

function FileText({ name, value }: { name: string; value: AutoPreview }) {
  return <div className="min-w-0 grid gap-1">
    <h4 className="m-0 font-medium text-[13px]">{name}</h4>
    {value.binary ? <p className="m-0 text-muted">二进制文件不在页面中打开。</p> :
      <pre className="m-0 whitespace-pre-wrap break-all bg-sunken rounded-lg p-2 text-[12px] select-text">{value.text || '无内容'}</pre>}
    {value.truncated && <span className="text-muted">预览已截断</span>}
  </div>
}

export default function AutoWorkResult({ id, work }: { id: string; work: AutoWork }) {
  const [file, setFile] = useState<AutoFile>()
  const [selected, setSelected] = useState<number>()
  const [log, setLog] = useState<string>()
  const [error, setError] = useState('')
  useEffect(() => {
    let live = true
    if (selected != null) autoFile(id, selected).then(f => { if (live) setFile(f) }).catch(() => { if (live) setError('无法预览此变更。') })
    return () => { live = false }
  }, [id, selected])
  return <section className="grid gap-2 min-w-0 rounded-xl bg-sunken px-4 py-3 text-[13px]" aria-label="执行记录">
    <h2 className="text-[14px] m-0 font-semibold">安全环境 · {names[work.state]}</h2>
    <p className="text-muted m-0" role="status">{work.reason || 'Sous 会自动准备安全环境、执行并检查。'}</p>
    {work.verify_exit != null && <p className="m-0">检查结果：开始前 {work.baseline_exit} → 完成后 {work.verify_exit} · {work.changes?.length ?? 0} 项变更</p>}
    {work.summary && <p className="m-0 whitespace-pre-wrap break-words"><span className="font-medium">助手说明：</span>{work.summary}</p>}
    {work.verify_exit != null && <details onToggle={e => {
      if (e.currentTarget.open && log === undefined) autoLog(id).then(x => setLog(x.text)).catch(() => setLog('暂时无法读取日志。'))
    }}><summary className="cursor-pointer font-medium">日志</summary>{log != null && <pre className="m-0 py-2 whitespace-pre-wrap break-all text-[12px] select-text">{log}</pre>}</details>}
    {work.changes?.length ? <details>
      <summary className="cursor-pointer font-medium">查看改动</summary>
      <ul className="m-0 p-0 grid gap-0.5 list-none py-2">
        {work.changes.map((c, i) => <li key={c.path}><button type="button" className="link text-left break-all" aria-pressed={selected === i} onClick={() => {
          if (selected !== i) { setFile(undefined); setError(''); setSelected(i) }
        }}>{changeNames[c.operation]} {c.path}</button></li>)}
      </ul>
      {error && <p role="alert" className="text-danger m-0">{error}</p>}
      {file && <div className="grid gap-2 sm:grid-cols-2"><FileText name="改动前" value={file.before} /><FileText name="改动后" value={file.after} /></div>}
    </details> : null}
  </section>
}
