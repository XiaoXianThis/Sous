// REST client for docs/api/core-hub-http.md.
import type {
  SysGraph, SysHistory, SysTrace, Attachment, Note, Approval, HubEvent, Inbox, Me, Memory, MemoryKind, Message,
  Node, Project, Run, Schedule, Task, Thread, Usage, Overview, Persona, RepoScan, MessageContext, Topic, Talk,
  WorkspaceCapabilities, SandboxDispatch, CloudWork, CloudCapacityPhase, SupervisorBinding, SupervisorChoice,
  SupervisorModelView, SupervisorModelUpdate,
} from './types'

import { workspaceRequest, workspaceJSON } from './workspace-transport'
import { workspacePasskey } from './workspace-passkey'
import { desktopPage, unlockDesktop } from './desktop-workspace'

const decoder = new TextDecoder()

export class ApiError extends Error {
  constructor(public status: number, public code: string, message: string, public details?: { candidates?: unknown }) {
    super(message)
  }
}

export function verifyWorkspaceIdentity() {
  return desktopPage() ? unlockDesktop() : workspacePasskey()
}

export async function request<T>(method: string, path: string, body?: unknown): Promise<T> {
  let res = await workspaceJSON<{ error?: { code?: string; message?: string; candidates?: unknown } }>(method, path, body)
  if (res.status === 401 && res.json?.error?.code === 'reauth') {
    await verifyWorkspaceIdentity()
    res = await workspaceJSON(method, path, body)
  }
  if (res.status >= 300) {
    const e = res.json?.error
    throw new ApiError(res.status, e?.code ?? 'http', e?.message ?? `HTTP ${res.status}`, e)
  }
  return res.json as T
}

async function upload(file: Blob, name: string): Promise<Attachment> {
  const bytes = new Uint8Array(await file.arrayBuffer())
  const res = await workspaceRequest('POST', `/api/v1/attachments?name=${encodeURIComponent(name)}`, bytes, { 'Content-Type': 'application/octet-stream' })
  const data = JSON.parse(decoder.decode(res.body) || '{}')
  if (res.status >= 300) throw new ApiError(res.status, data?.error?.code ?? 'http', data?.error?.message ?? `HTTP ${res.status}`)
  return data as Attachment
}

export const api = {
  loadSandboxDispatch: (taskID: string) => request<{ dispatch: SandboxDispatch | null }>('GET', `/api/v1/tasks/${encodeURIComponent(taskID)}/sandbox-dispatch`),
  requestSandboxDispatch: (taskID: string) => request<{ dispatch: SandboxDispatch }>('POST', `/api/v1/tasks/${encodeURIComponent(taskID)}/sandbox-dispatch`, {}),
  cancelSandboxDispatch: (id: string) => request<{ dispatch: SandboxDispatch }>('POST', `/api/v1/sandbox-dispatch/${encodeURIComponent(id)}/cancel`, {}),
  loadCloudWork: (taskID: string) => request<{ job: CloudWork | null; capacity_phase?: CloudCapacityPhase }>('GET', `/api/v1/tasks/${encodeURIComponent(taskID)}/cloud-work`),
  requestCloudWork: (taskID: string, body: { request_id: string; task_revision: number; script: string; files?: Record<string, string>; base_job_id?: string }) => request<{ job: CloudWork }>('POST', `/api/v1/tasks/${encodeURIComponent(taskID)}/cloud-work`, body),
  cancelCloudWork: (id: string) => request<{ job: CloudWork }>('POST', `/api/v1/cloud-work/${encodeURIComponent(id)}/cancel`, {}),

  cloudWorkResults: (id: string) => request<{ files: Record<string, string> | null }>('GET', `/api/v1/cloud-work/${encodeURIComponent(id)}/results`),
  projectCloudResults: (id: string) => request<{ results: CloudWork[] }>('GET', `/api/v1/projects/${encodeURIComponent(id)}/cloud-work-results`),

  capabilities: () => request<WorkspaceCapabilities>('GET', '/api/v1/capabilities'),
  selectSupervisor: (selection: SupervisorChoice, generation: number, reconnect = false) =>
    request<SupervisorBinding>('PUT', '/api/v1/supervisor/binding', { selection, generation, reconnect }),
  supervisorModel: () => request<SupervisorModelView>('GET', '/api/v1/supervisor/model'),
  applySupervisorModel: (body: SupervisorModelUpdate) =>
    request<{ model: SupervisorModelView; supervisor: SupervisorBinding }>('PUT', '/api/v1/supervisor/model', body),
  me: () => request<Me>('GET', '/api/v1/me'),
  threads: (projectId = '') =>
    request<{ threads: Thread[] }>('GET', `/api/v1/threads${projectId ? `?project_id=${encodeURIComponent(projectId)}` : ''}`),
  thread: (id: string) => request<Thread>('GET', `/api/v1/threads/${id}`),
  createThread: (title: string, projectId = '') =>
    request<Thread>('POST', '/api/v1/threads', { title, ...(projectId && { project_id: projectId }) }),
  messages: (threadId: string, before = 0) =>
    request<{ messages: Message[]; last_seq: number }>(
      'GET',
      `/api/v1/threads/${threadId}/messages?limit=50${before ? `&before=${before}` : ''}`,
    ),
  notes: (params: { status?: string; project_id?: string; q?: string } = {}) => request<{ notes: Note[] }>('GET', `/api/v1/notes?${new URLSearchParams(params)}`),
  createNote: (text: string, projectId = '', attachments: string[] = []) => request<Note>('POST', '/api/v1/notes', { text, project_id: projectId, attachments }),
  updateNote: (id: string, patch: Partial<Pick<Note, 'text' | 'project_id' | 'status'>>) => request<Note>('PATCH', `/api/v1/notes/${id}`, patch),
  deleteNote: (id: string) => request<void>('DELETE', `/api/v1/notes/${id}`),
  memories: (q = '', kind = '') =>
    request<{ memories: Memory[]; kinds: MemoryKind[] }>(
      'GET',
      `/api/v1/memories?${new URLSearchParams({ ...(q && { q }), ...(kind && { kind }) })}`,
    ),
  createMemory: (kind: MemoryKind, content: string) => request<Memory>('POST', '/api/v1/memories', { kind, content }),
  updateMemory: (id: string, kind: MemoryKind, content: string) =>
    request<Memory>('PUT', `/api/v1/memories/${id}`, { kind, content }),
  deleteMemory: (id: string) => request<{ ok: boolean }>('DELETE', `/api/v1/memories/${id}`),
  nodes: () => request<{ nodes: Node[] }>('GET', '/api/v1/nodes'),
  runs: (threadId: string) => request<{ runs: Run[] }>('GET', `/api/v1/runs?thread_id=${encodeURIComponent(threadId)}`),
  run: (id: string) => request<{ run: Run; events: HubEvent[]; approvals: Approval[] }>('GET', `/api/v1/runs/${id}`),
  runText: async (id: string, what: 'log' | 'diff') => {
    const res = await workspaceRequest('GET', `/api/v1/runs/${id}/${what}`)
    if (res.status >= 300) throw new Error(`HTTP ${res.status}`)
    return decoder.decode(res.body)
  },
  cancelRun: (id: string) => request<{ ok: boolean }>('POST', `/api/v1/runs/${id}/cancel`),
  messageRun: (id: string, text: string) => request<{ ok: boolean }>('POST', `/api/v1/runs/${id}/message`, { text }),
  decide: (id: string, optionId: string, note = '') =>
    request<{ ok: boolean }>('POST', `/api/v1/approvals/${id}/decide`, { option_id: optionId, note }),
  approvals: (status = 'pending') => request<{ approvals: Approval[] }>('GET', `/api/v1/approvals?status=${status}`),
  inbox: () => request<Inbox>('GET', '/api/v1/inbox'),
  tasks: (status = '') => request<{ tasks: Task[] }>('GET', `/api/v1/tasks${status ? `?status=${status}` : ''}`),
  task: (id: string) => request<{ task: Task; runs: Run[]; subtasks: Task[] }>('GET', `/api/v1/tasks/${id}`),
  createTask: (t: Partial<Task> & { dispatch?: boolean; thread_id?: string }) => request<Task>('POST', '/api/v1/tasks', t),
  patchTask: (id: string, t: Partial<Task> & { status?: string; reason?: string }) =>
    request<Task>('PATCH', `/api/v1/tasks/${id}`, t),
  cancelTask: (id: string) => request<Task>('POST', `/api/v1/tasks/${id}/cancel`, {}),
  /** The user's review of a task waiting for one (decision 0022). */
  verdict: (id: string, pass: boolean, reason = '') => request<Task>('POST', `/api/v1/tasks/${id}/verdict`, { pass, reason }),
  /** Review a finished task again: by the model, a reviewing agent or the user. */
  reviewTask: (id: string, by: 'model' | 'agent' | 'user') => request<Task>('POST', `/api/v1/tasks/${id}/review`, { by }),
  projects: () => request<{ projects: Project[] }>('GET', '/api/v1/projects'),
  createProject: (p: Partial<Project>) => request<Project>('POST', '/api/v1/projects', p),
  updateProject: (id: string, p: Partial<Project>) => request<Project>('PATCH', `/api/v1/projects/${id}`, p),
  deleteProject: (id: string) => request<{ ok: boolean }>('DELETE', `/api/v1/projects/${id}`),
  archiveProject: (id: string) => request<Project>('POST', `/api/v1/projects/${id}/archive`),
  activateProject: (id: string) => request<Project>('POST', `/api/v1/projects/${id}/activate`),
  pauseRun: (id: string) => request<{ ok: boolean }>('POST', `/api/v1/runs/${id}/pause`, {}),
  resumeRun: (id: string, text = '') => request<{ ok: boolean }>('POST', `/api/v1/runs/${id}/resume`, { text }),
  schedules: () => request<{ schedules: Schedule[] }>('GET', '/api/v1/schedules'),
  createSchedule: (s: Partial<Schedule>) => request<Schedule>('POST', '/api/v1/schedules', s),
  updateSchedule: (id: string, s: Partial<Schedule>) => request<Schedule>('PATCH', `/api/v1/schedules/${id}`, s),
  deleteSchedule: (id: string) => request<{ ok: boolean }>('DELETE', `/api/v1/schedules/${id}`),
  runSchedule: (id: string) => request<{ ok: boolean }>('POST', `/api/v1/schedules/${id}/run`, {}),
  usage: (days: number, tz: string) =>
    request<Usage>('GET', `/api/v1/usage?${new URLSearchParams({ days: String(days), tz })}`),
  /** Sends a message; without a topic it starts one (its id is the message id). */
  send: (threadId: string, content: string, context?: MessageContext, attachments?: string[], topicId = '') =>
    request<{ message_id: string; seq: number; topic_id: string }>('POST', `/api/v1/threads/${threadId}/messages`, {
      content, context, attachments, ...(topicId && { topic_id: topicId }),
    }),
  topics: (threadId: string) =>
    request<{ topics: Topic[]; earlier: { count: number; last?: Message } }>('GET', `/api/v1/threads/${threadId}/topics`),
  topic: (id: string) => request<Topic>('GET', `/api/v1/topics/${encodeURIComponent(id)}`),
  /** A topic's messages; '' is the thread's messages from before topics. */
  topicMessages: (threadId: string, topicId: string, before = 0) =>
    request<{ messages: Message[]; last_seq: number }>(
      'GET',
      `/api/v1/threads/${threadId}/messages?limit=200&topic=${encodeURIComponent(topicId)}${before ? `&before=${before}` : ''}`,
    ),
  patchTopic: (id: string, patch: { title?: string; status?: 'open' | 'closed' }) =>
    request<Topic>('PATCH', `/api/v1/topics/${encodeURIComponent(id)}`, patch),
  /** Takes an attached message back into the topic it started. */
  moveMessage: (id: string, topicId: string) => request<Message>('POST', `/api/v1/messages/${encodeURIComponent(id)}/move`, { topic_id: topicId }),
  taskTalk: (id: string) => request<{ talk: Talk[] }>('GET', `/api/v1/tasks/${encodeURIComponent(id)}/talk`),
  /** Stores a file for a message to refer to; the Hub decides its type from the bytes. */
  upload: (file: Blob, name: string) => upload(file, name),

  systemGraph: () => request<SysGraph>('GET', '/api/v1/system/graph'),
  systemHistory: (since?: number) => request<SysHistory>('GET', `/api/v1/system/history${since === undefined ? '' : `?since=${since}`}`),
  systemTrace: (kind: 'task' | 'run' | 'thread', id: string) => request<SysTrace>('GET', `/api/v1/system/trace?${kind}_id=${encodeURIComponent(id)}`),

  // M5 workbench
  overview: () => request<Overview>('GET', '/api/v1/overview'),
  personas: () => request<{ personas: Persona[] }>('GET', '/api/v1/personas'),
  createPersona: (p: Partial<Persona>) => request<Persona>('POST', '/api/v1/personas', p),
  updatePersona: (id: string, p: Partial<Persona>) => request<Persona>('PATCH', `/api/v1/personas/${id}`, p),
  deletePersona: (id: string) => request<unknown>('DELETE', `/api/v1/personas/${id}`),
  repos: () => request<{ repos: RepoScan[] }>('GET', '/api/v1/repos'),

}
