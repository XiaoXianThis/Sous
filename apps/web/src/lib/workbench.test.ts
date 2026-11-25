import { describe, expect, it } from 'vitest'
import { locationsOf, runMeta } from './workbench'
import type { Overview } from './types'

const node = (id: string, extra = {}) =>
  ({ id, name: id, online: true, role: 'dev', os: 'darwin', concurrency: 2, agents: [], ...extra }) as never
const project = (id: string, nodes: string[] = [], extra = {}) =>
  ({ id, name: id, repo_url: '', nodes: nodes.map((n) => ({ node_id: n, path: '/x', priority: 0, source: 'scan' })), ...extra }) as never
const run = (id: string, task_id: string, extra = {}) =>
  ({
    id, task_id, node_id: 'mac', status: 'running', agent: 'opencode', purpose: 'work', options: {},
    persona: '', created_at: 1, ...extra,
  }) as never

function overview(partial: Partial<Overview> = {}): Overview {
  return {
    projects: [project('p', ['mac']), project('misc')],
    nodes: [node('mac')],
    personas: [{ id: 'be', name: '后端', glyph: '后', color: 'purple', agent: 'opencode' } as never],
    tasks: [],
    runs: [],
    approvals: [],
    discovered: [],
    ...partial,
  }
}

describe('locations', () => {
  it('shows machines, the deploy target and the remote', () => {
    const o = overview({
      projects: [
        project('p', ['mac'], {
          repo_url: 'git@github.com:owner/repo.git',
          remote_key: 'github.com/owner/repo',
          deploy: { node_id: 'srv', path: '/srv/app', command: 'deploy' },
        }),
      ],
      nodes: [node('mac'), node('srv', { role: 'server', os: 'linux', online: false })],
    })
    const locations = locationsOf(o.projects[0], new Map(o.nodes.map((n) => [n.id, n])))
    expect(locations.map((l) => [l.kind, l.name, l.online])).toEqual([
      ['node', 'mac', true],
      ['deploy', 'srv', false],
      ['remote', 'GitHub', undefined],
    ])
    expect(locations[2].href).toBe('https://github.com/owner/repo')
  })

  it('has no locations for misc', () => {
    expect(locationsOf(project('misc'), new Map())).toEqual([])
  })
})

describe('run meta', () => {
  const agentInfo = {
    name: 'opencode', title: 'OpenCode',
    options: [
      { id: 'model', values: [{ value: 'opus', name: 'Opus 4.1' }], current: 'opus' },
      { id: 'thought_level', values: [{ value: 'high', name: '高' }, { value: 'low', name: '低' }], current: 'low' },
    ],
    defaults: {},
  }
  const info = { agents: [agentInfo] } as never

  it('reads the run options and maps them to readable names', () => {
    const r = run('r1', 't1', { options: { model: 'opus', thought_level: 'high' } })
    expect(runMeta(r, info)).toEqual({ agentTitle: 'OpenCode', model: 'Opus 4.1', effort: '高' })
  })

  it('falls back to the machine defaults', () => {
    const withDefault = { agents: [{ ...agentInfo, defaults: { model: 'opus' } }] } as never
    expect(runMeta(run('r1', 't1'), withDefault)).toMatchObject({ model: 'Opus 4.1', effort: '低' })
  })

  it('does not invent a model the agent never reported', () => {
    expect(runMeta(run('r1', 't1'), {} as never)).toEqual({ agentTitle: 'opencode', model: '', effort: '' })
  })
})
