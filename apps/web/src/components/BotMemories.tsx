import { useEffect, useRef, useState } from 'react'
import { useChat } from '../lib/app'
import { botApi, type BotMemoryPage } from '../lib/bot-api'
import type { MemoryKind, Project } from '../lib/types'

const kindNames: Record<MemoryKind, string> = { profile: '关于你', project: '项目', lesson: '经验', note: '其他' }

export default function BotMemories({ id, projects }: { id: string; projects: Project[] }) {
  const { memoryRev } = useChat()
  const [page, setPage] = useState<BotMemoryPage>()
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState('')
  const generation = useRef(0)

  async function load(cursor?: string) {
    const request = ++generation.current
    setLoading(true); setError('')
    try {
      const next = await botApi.memories(id, { cursor })
      if (request !== generation.current) return
      setPage((old) => cursor && old ? { ...next, memories: [...new Map([...old.memories, ...next.memories].map((m) => [m.id, m])).values()] } : next)
    } catch (e) {
      if (request === generation.current) setError((e as Error).message)
    } finally {
      if (request === generation.current) setLoading(false)
    }
  }

  useEffect(() => {
    setPage(undefined)
    void load()
    return () => { generation.current++ }
  }, [id, memoryRev])

  return <section aria-label="记忆" className="bc-form-grid" aria-busy={loading}>
    {page?.memories.length ? <dl className="bc-form-grid">
      {page.memories.map((m) => <div className="bc-form-readonly" key={m.id}>
        <dt>{kindNames[m.kind] ?? m.kind}{m.scope && ` · ${projects.find((p) => p.id === m.scope)?.name ?? m.scope}`}</dt>
        <dd className="selectable whitespace-pre-wrap">{m.content}</dd>
      </div>)}
    </dl> : page && <p className="bc-readonly-empty">无</p>}
    {loading && !page && <p className="bc-fine">正在读取记忆…</p>}
    {error && <p className="bc-fine" role="alert">{error}</p>}
    {page?.next_cursor && <button type="button" className="bc-more bc-aux" disabled={loading} onClick={() => void load(page.next_cursor)}>更多</button>}
  </section>
}
