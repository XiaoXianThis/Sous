import { useContext, useEffect, useReducer, useState, type FormEvent } from 'react'
import { api, ApiError } from './api'
import { SupervisorBindingContext } from './direct-workspace'
import { editSupervisorModel, isSavedSupervisorConnection, supervisorModelDraft, supervisorModelUpdate } from './reduce'
import type { SupervisorBinding, SupervisorChoice, SupervisorModelUpdate, SupervisorModelView } from './types'

export type ManagedSupervisorBinding = SupervisorBinding & { generation: number; selection: SupervisorChoice; choices: SupervisorChoice[] }

type Feedback = { kind: 'error' | 'saved'; text: string }

export function useSupervisorSettings(binding: ManagedSupervisorBinding) {
  const update = useContext(SupervisorBindingContext)
  const { generation, selection } = binding
  const [selected, setSelected] = useState<{ from: SupervisorChoice; choice: SupervisorChoice }>()
  const choice = selected?.from === selection ? selected.choice : selection
  const [pending, setPending] = useState<'binding' | 'model'>()
  const [feedback, setFeedback] = useState<Feedback>()
  const [profile, setProfile] = useState<{ generation: number; view?: SupervisorModelView; revision?: number }>()
  const current = profile?.generation === generation ? profile : undefined
  const reconnect = choice === 'acp' && selection === 'acp' && !binding.notice

  useEffect(() => {
    if (current) return
    let active = true
    void api.supervisorModel().then(
      view => { if (active) setProfile({ generation, view }) },
      () => { if (active) setProfile({ generation }) },
    )
    return () => { active = false }
  }, [current, generation])

  function select(choice: SupervisorChoice) {
    setSelected({ from: selection, choice })
    setFeedback(undefined)
  }

  async function apply(model?: SupervisorModelUpdate) {
    if (pending) return
    setPending(model ? 'model' : 'binding')
    setFeedback(undefined)
    try {
      if (model) {
        const result = await api.applySupervisorModel(model)
        update(result.supervisor)
        setProfile(last => ({ generation: result.supervisor.generation ?? generation, view: result.model, revision: (last?.revision ?? 0) + 1 }))
        setFeedback({ kind: 'saved', text: '连接测试通过，已保存并应用主管模型。工作区保留已有任务、记忆和对话。' })
      } else {
        const result = await api.selectSupervisor(choice, generation, reconnect)
        update(result)
        // Even an idempotent binding change can follow a manual profile edit.
        setProfile(undefined)
        setFeedback({ kind: 'saved', text: '已应用。工作区保留已有任务、记忆和对话。' })
      }
      setSelected(undefined)
    } catch (e) {
      let text = model ? '无法保存主管模型，请确认工作区连接和身份验证后重试。' : '无法切换主管，请确认工作区连接和身份验证后重试。'
      if (e instanceof ApiError) {
        if (e.code === 'binding_stale') {
          text = '主管设置已在别处更改。请查看当前设置后再试。'
          try { update((await api.capabilities()).supervisor) } catch { /* leave the original error visible */ }
          setProfile(undefined)
        } else if (e.code === 'binding_busy') {
          text = '主管正在回复。请等本轮结束或停止本轮后再试。'
        } else if (e.code === 'binding_unavailable' && choice === 'acp') {
          text = model
            ? 'Sous ACP 未通过连接测试，现有设置没有改变。请检查地址、模型 ID 和密钥，再试一次。'
            : 'Sous ACP 未通过连接测试，现有绑定没有改变。请检查本机 supervisor.yaml 和模型服务，再试一次。'
        } else if (e.status === 400) {
          text = e.message
        }
      }
      setFeedback({ kind: 'error', text })
    } finally {
      setPending(undefined)
    }
  }

  return {
    choice, select, pending, feedback, reconnect,
    profile: current?.view, profileRevision: current?.revision ?? 0, loadFailed: !!current && !current.view,
    reload: () => setProfile(undefined),
    applyBinding: () => void apply(),
    applyModel: (model: SupervisorModelUpdate) => void apply(model),
    clearFeedback: () => setFeedback(undefined),
  }
}

export function useSupervisorModelForm(view: SupervisorModelView, generation: number, save: (update: SupervisorModelUpdate) => void, clearFeedback: () => void) {
  const [draft, edit] = useReducer(editSupervisorModel, view, supervisorModelDraft)
  const sameConnection = isSavedSupervisorConnection(view, draft)
  return {
    draft,
    keepKey: sameConnection && view.key_set,
    canClearKey: sameConnection && (view.key_set || !!view.notice),
    edit: (change: Parameters<typeof editSupervisorModel>[1]) => { edit(change); clearFeedback() },
    submit: (event: FormEvent<HTMLFormElement>) => {
      event.preventDefault()
      save(supervisorModelUpdate(draft, generation))
    },
  }
}
