// Shared project locations and task/Run labels.
import type { AgentInfo, GitState, Node, Overview, Persona, Project, Run, Task } from './types'

export interface Location {
  kind: 'node' | 'deploy' | 'remote'
  id: string
  name: string
  icon: string
  online?: boolean
  title?: string
  href?: string
  /** Machine places: the project's directory there and where its checkout stands. */
  path?: string
  git?: GitState
  project?: string
}


/** The persona of a task, else the one a run names. */
export function personaFor(o: Pick<Overview, 'personas'>, task?: Task, run?: Run): Persona | undefined {
  if (task?.persona_id) {
    const p = o.personas.find((x) => x.id === task.persona_id)
    if (p) return p
  }
  if (run?.persona) return o.personas.find((x) => x.name === run.persona)
  return undefined
}


/** The agent, model and thinking effort a run shows. */
export interface RunMeta {
  agentTitle: string
  model: string
  effort: string
}

export function runMeta(run: Run, node?: Node): RunMeta {
  const info = node?.agents?.find((a) => a.name === run.agent)
  const opts = run.options ?? {}
  return {
    agentTitle: info?.title || run.agent || 'agent',
    model: optionName(info, 'model', opts.model),
    effort: optionName(info, 'thought_level', opts.thought_level || opts.effort || opts.reasoning_effort),
  }
}

function optionName(info: AgentInfo | undefined, id: string, value?: string): string {
  const opt = info?.options?.find((o) => o.id === id)
  if (!value) value = info?.defaults?.[id] || opt?.current || ''
  if (!opt) return value || ''
  if (!value) return '默认'
  return opt.values.find((v) => v.value === value)?.name || value
}


export function isArchived(p: Project): boolean {
  return (p.archived_at ?? 0) > 0
}


export function locationsOf(p: Project, nodes: Map<string, Node>): Location[] {
  const out: Location[] = []
  for (const pn of p.nodes) {
    const n = nodes.get(pn.node_id)
    out.push({
      kind: 'node',
      id: pn.node_id,
      name: n?.name ?? '未知机器',
      icon: n?.role === 'server' ? 'server' : 'laptop',
      online: n?.online ?? false,
      title: [n?.name ?? pn.node_id, n ? osText(n.os) : '', pn.path].filter(Boolean).join(' · '),
      path: pn.path,
      git: pn.git,
      project: p.id,
    })
  }
  if (p.deploy) {
    const n = nodes.get(p.deploy.node_id)
    out.push({
      kind: 'deploy',
      id: p.deploy.node_id,
      name: n?.name ?? '服务器',
      icon: 'rocket',
      online: n?.online ?? false,
      title: [n?.name ?? '服务器', p.deploy.path, p.deploy.command].filter(Boolean).join(' · '),
    })
  }
  const host = remoteHost(p)
  if (host) {
    out.push({
      kind: 'remote',
      id: host,
      name: remoteName(host),
      icon: 'link',
      title: p.repo_url || p.remote_key || host,
      href: remoteURL(p.repo_url),
    })
  }
  return out
}

function osText(os: string): string {
  if (os === 'darwin') return 'Mac'
  if (os === 'windows') return 'PC'
  if (os === 'linux') return 'Linux'
  return os
}

function remoteHost(p: Project): string {
  const key = p.remote_key || ''
  if (key) return key.split('/')[0]
  const u = p.repo_url || ''
  const m = u.match(/^git@([^:]+):/) || u.match(/^https?:\/\/([^/]+)/)
  return m ? m[1] : ''
}

function remoteName(host: string): string {
  if (host === 'github.com') return 'GitHub'
  if (host === 'gitlab.com') return 'GitLab'
  return host
}

function remoteURL(repo: string): string {
  if (!repo) return ''
  if (/^https?:\/\//.test(repo)) return repo
  const m = repo.match(/^git@([^:]+):(.+?)(?:\.git)?$/)
  return m ? `https://${m[1]}/${m[2].replace(/\.git$/, '')}` : ''
}

/** One repository the machines found that no project claims yet. */
