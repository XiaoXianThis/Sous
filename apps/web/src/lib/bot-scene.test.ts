import { describe, expect, it } from 'vitest'
import { freeTeamSlots, helperLabel, sceneTeams, teamTasksOf } from './bot-scene'
import type { HelperTask } from './helper-tasks'
import type { Project } from './types'

const project = (id: string, archived_at = 0): Project =>
  ({ id, name: id, repo_url: '', default_mode: '', default_agent: '', nodes: [], created_at: 0, updated_at: 0, archived_at })
const task = (id: string, project_id: string, state: string): HelperTask =>
  ({ id, title: id, project_id, thread_id: '', topic_id: '', kind: 'dev', state, helper: 'codex', changes: 0, verify_exit: 0, created_at: 0, updated_at: 0 })

describe('project teams', () => {
  it('draws the same assignments in the team and scene, beside their own lead', () => {
    const tasks = [task('测试', '官网', 'queued'), task('登录页', '官网', 'running'), task('旧任务', '官网', 'done'), task('独立任务', 'misc', 'running')]
    const teams = sceneTeams([project('官网'), project('后台'), project('misc'), project('旧项目', 1)], tasks)
    expect(teams.map((team) => team.name)).toEqual(['主管', '官网', '后台'])
    expect(teams[1].tasks).toEqual(teamTasksOf('官网', tasks))
    expect(teams[1].tasks.map(helperLabel)).toEqual(['codex · 登录页', 'codex · 测试'])
    expect(teams[0].tasks.map((t) => t.title)).toEqual(['独立任务'])
    expect(teams[2].tasks).toEqual([])
  })

  it('only consumes a slot while running and does not invent an unknown limit', () => {
    const tasks = teamTasksOf('官网', [task('等待', '官网', 'queued'), task('启动', '官网', 'running')])
    const running = tasks.filter((t) => t.state === 'running').length
    expect(freeTeamSlots(2, running)).toBe(1)
    expect(freeTeamSlots(1, running)).toBe(0)
    expect(freeTeamSlots(undefined, 0)).toBe(0)
  })
})
