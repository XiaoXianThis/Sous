// Public Bot chat transport; see docs/api/core-bot-chat.md.
import { request } from './api'
import type { Attachment, Memory } from './types'
import type { HelperState, MergeSelection, ReviewRetryPin } from './helper-tasks'

export interface Bot {
  id: string
  kind: 'supervisor' | 'lead'
  project_id?: string
  name: string
  avatar: { kind: 'initial' | 'pattern' | 'image'; value: string }
  persona: string
  profile_version: number
  perm_version: number
  archived_at?: number
}

export interface BotTaskStatus { state: string; phase?: string; has_todo?: boolean }

export interface BotConversation {
  task_states?: BotTaskStatus[]
  id: string
  kind: 'main' | 'topic' | 'agent'
  bot_id: string
  project_id?: string
  parent_id?: string
  subject_id?: string
  title: string
  archived: boolean
  read_only: boolean
  updated_at: number
  last_message_seq: number
  unread_count: number
  needs_user_count: number
  running_count: number
  last_message?: { id: string; seq: number; kind: BotMessage['kind']; body_excerpt: string; at: number }
  agent?: BotAgent
}

export interface BotReceipt {
  recipient: string
  authority: 'instruction' | 'data'
  state: 'sending' | 'delivered' | 'read' | 'replied' | 'undelivered'
  reason?: 'stopped' | 'expired' | 'session_lost'
  delivered_at?: number
  read_at?: number
  replied_at?: number
  reply_message_id?: string
  session_lost?: boolean
}

export interface BotMessage {
  id: string
  seq: number
  conversation_id: string
  from: string
  to: string[]
  copies: string[]
  kind: 'chat' | 'info' | 'ask' | 'delegate' | 'report' | 'steer' | 'stop'
  authority: 'instruction' | 'data'
  body: string
  attachments: Attachment[]
  refs: string[]
  reply_to_id?: string
  quote?: { message_id: string; body: string; attachments: Attachment[] }
  handoff?: { by?: string; original_message_id?: string; target_conversation_id?: string; target_message_id?: string }
  about: { type: string; id: string }[]
  urgent: boolean
  wait: boolean
  deadline?: number
  expired_outcome?: BotExpiredOutcome
  closed_reason?: 'stopped'
  options?: string[]
  presentation: 'bubble' | 'event' | 'todo' | 'run_log'
  run_log?: string
  /** One-line summary written by Core; older messages don't have it. */
  summary?: string
  result_summary?: string
  report_kind?: 'result' | 'status' | 'approval' | 'delivery'
  report_state?: string
  /** On a moved message: the supervisor's separate note, already shown as its summary. */
  note_id?: string
  legacy: boolean
  receipts: BotReceipt[]
  model_failure?: { turn_no: number; retryable: boolean; reason?: 'tool_arguments' | 'model_limit' | 'model_unconfirmed'; cause?: ModelFailureCause; http_status?: number; retry_attempt?: number; retry_exhausted?: boolean }
  /** On a user message the supervisor moved: the lead's copy, its receipt and its actual reply. */
  relay?: BotRelay
  created_at: number
  client_message_id?: string
}

export interface BotRelay {
  conversation_id: string
  message_id: string
  recipient: string
  state: BotReceipt['state']
  reply_message_id?: string
  reply?: string
  replied_at?: number
  /** The lead's failed turn on the copy, with the same cause fields as the original's. */
  model_failure?: BotMessage['model_failure']
}

/** Core's closed set of model-call failure causes (provider.Cause*). */
export type ModelFailureCause = 'rate_limited' | 'quota_exhausted' | 'auth_failed' | 'model_unavailable' | 'bad_request'
  | 'context_too_long' | 'upstream_error' | 'timeout' | 'network' | 'stream_error'

export interface BotPart {
  id: string
  kind: 'legacy' | 'meeting' | 'compacted'
  first_seq?: number
  covers_up_to: number
  created_at: number
  read_only: boolean
  summary?: string
}

interface PermissionValues {
  project_ids: string[]
  max_parallel: number
  helpers: string[]
  pool_ids: string[]
  tools: string[]
  network: 'off' | 'configured'
  auto_merge: boolean
  budget?: { limit: number; unit: string; window: string }
}

export interface BotPermissions {
  version: number
  requested: PermissionValues
  effective: PermissionValues
  unsupported: string[]
}

export type BotDelivery = 'queue' | 'piggyback' | 'interrupt'

export interface BotAgent {
  id: string
  task_id: string
  state: string
  phase?: string
  has_todo?: boolean
  idle_since?: number
  delivery_modes?: BotDelivery[]
  default_delivery?: BotDelivery
  can_stop?: boolean
  delegation_id?: string
  result_task_id?: string
}

export interface BotMachine {
  configured_slots: number
  active_leases: number
}

export interface BotQuotaPool {
  id: string
  label: string
  source: 'provider' | 'account'
  configured_limit: number
  effective_limit: number
  active_leases: number
  waiting_count: number
  state: 'normal' | 'full' | 'cooldown' | 'unavailable'
  retry_at?: number
  config_version: number
}

export interface BotWorkWarning {
  id: string
  project_id: string
  kind: 'declared_overlap' | 'observed_overlap' | 'merge_conflict'
  tasks: { task_id: string; agent_id?: string; conversation_id?: string; title: string }[]
  paths: string[]
  path_count: number
  state: 'active' | 'resolved'
  revision: number
  anchor_message_id?: string
  updated_at: number
}

export interface BotTeamItem {
  id: string
  task_id: string
  follows?: string
  helper_id: string
  agent_id?: string
  delegation_id?: string
  conversation_id?: string
  title: string
  state: HelperState
  phase?: string
  has_todo?: boolean
  reason_code?: string
  pool_id?: string
  retry_at?: number
  started_at?: number
  idle_since?: number
  machine_queue_pos?: number
  merge_queue_pos?: number
  updated_at: number
  delivery_modes?: BotDelivery[]
  file_count?: number
  lines_added?: number
  lines_removed?: number
}

export interface BotTeamState {
  bot_id: string
  max_parallel: number
  running_count: number
  queued_count: number
  items: BotTeamItem[]
  pools?: BotQuotaPool[]
  machine?: BotMachine
  waiting_counts?: Record<string, number>
}

export type BotExpiredOutcome = 'reminded' | 'closed'
export type BotTodoKind = 'plan' | 'ask' | 'blocked_change' | 'blocked_work' | 'access'
export interface BotMergeTodo extends Partial<ReviewRetryPin> {
  review_reason?: string
  task_id: string
  revision: number
  reason?: string
  paths?: string[]
  path_count: number
  approval?: boolean
  review_status?: 'pending' | 'changed'
  approval_pin?: MergeSelection
}
export interface BotTodo {
  id: string
  kind: BotTodoKind
  source_id: string
  bot_id: string
  conversation_id?: string
  message_id?: string
  title?: string
  detail?: string
  created_at: number
  deadline?: number
  expired_outcome?: BotExpiredOutcome
  merge_todo?: BotMergeTodo
  revision?: number
  reason_code?: string
  action?: { type: 'review_plan' | 'reply' | 'review_change' | 'open_access' | 'open_task' | 'open_helper_settings'; object_id: string; kind?: 'retry_install'; label?: string }
}
export type BotTodoChange = Pick<BotTodo, 'kind' | 'source_id' | 'conversation_id' | 'message_id' | 'reason_code'> & {
  todo_id: string; action: 'upsert' | 'remove'
}

export interface BotCandidate { project_id: string; bot_id: string; conversation_id: string; name: string }
export interface BotSend {
  client_message_id: string
  body: string
  attachment_ids?: string[]
  reply_to_id?: string
  to?: string
  note_ids?: string[]
  delivery?: BotDelivery
  kind?: BotMessage['kind']
  delegation_id?: string
}
export interface BotAccepted {
  message_id: string
  conversation_id: string
  seq: number
  receipt_state: 'sending'
  replayed: boolean
}

export interface BotCollaboration {
  id: string
  participants: string[]
  topic: string
  started_at?: number
  ended_at?: number
  read_only: boolean
  legacy_thread_id?: string
  stop_reason?: string
  paused_reason?: 'hourly_quota'
  resume_at?: number
}
export interface BotCollaborationMessage {
  id: string
  seq: number
  collaboration_id: string
  sender: string
  recipient: string
  intent: 'ask' | 'tell'
  body: string
  summary: string
  created_at: number
  state: string
}
export type BotQuestionLayer = 'lead' | 'supervisor' | 'user' | 'subagent'
export interface BotCollaborationQuestion {
  id: string
  conversation_id: string
  collaboration_id?: string
  from: string
  to: string
  holder_layer: BotQuestionLayer
  deadline: number | null
  status: string
  summary?: string
  created_at: number
  updated_at: number
  user_message_id?: string
}
export interface BotCollaborationEscalation {
  question_id: string
  conversation_id: string
  collaboration_id?: string
  from_layer: BotQuestionLayer
  to_layer: BotQuestionLayer
  waited_minutes: number
  at: number
  automatic: boolean
}
export interface BotCollaborationDetail {
  collaboration: BotCollaboration
  messages: BotCollaborationMessage[]
  events: { seq: number; ts: number; type: string; payload: unknown }[]
}
export type BotCollaborationChange = { collaboration_id: string; reason: string }
export type BotCollaborationQueueChange = BotCollaborationChange & { bot_id: string }

interface Watermark { last_seq: number }
export type BotMessagesPage = Watermark & { messages: BotMessage[]; parts: BotPart[]; next_before?: string; question_events?: BotCollaborationEscalation[] }
type BotTodoCountKind = Exclude<BotTodoKind, 'blocked_work'> | 'blocked'
export type BotTodoPage = Watermark & { todos: BotTodo[]; counts: Record<Exclude<BotTodoCountKind, 'blocked'>, number> & { blocked?: number }; counts_truncated?: BotTodoCountKind[]; next_cursor?: string }
export type BotConversationPage = Watermark & { conversations: BotConversation[]; next_cursor?: string }
export type BotConversationDetail = Watermark & { conversation: BotConversation; bot: Bot; children: BotConversation[]; agent?: BotAgent }
export type BotQuotaPage = Watermark & { pools: BotQuotaPool[] }
export type BotWarningPage = Watermark & { warnings: BotWorkWarning[]; next_cursor?: string }
export type BotTeamChange = { bot_id: string; task_id?: string; conversation_id?: string; reason: 'queued' | 'running' | 'state' | 'permissions' | 'session' | 'wait' | 'merge' }
export type BotMemoryPage = Watermark & { memories: (Memory & { scope?: string })[]; next_cursor?: string }

function path(base: string, params: Record<string, string | undefined> = {}) {
  const query = new URLSearchParams()
  for (const [key, value] of Object.entries(params)) if (value) query.set(key, value)
  return `/api/v1/${base}${query.size ? `?${query}` : ''}`
}
const botPath = (id: string) => `bots/${encodeURIComponent(id)}`
const conversationPath = (id: string) => `conversations/${encodeURIComponent(id)}`

const collaborationsPath = 'bot/collaborations'
const collaborationPath = (id: string) => `${collaborationsPath}/${encodeURIComponent(id)}`

export const botApi = {
  collaborations: (bot_id?: string) => request<{ items: BotCollaboration[] }>('GET', path(collaborationsPath, { bot_id })),
  collaboration: (id: string) => request<BotCollaborationDetail>('GET', path(collaborationPath(id))),
  stopCollaboration: (id: string) => request<{ collaboration: BotCollaboration }>('POST', path(`${collaborationPath(id)}/stop`)),
  collaborationQueue: (bot_id: string) => request<{ total: number }>('GET', path(`${collaborationsPath}/queue`, { bot_id })),
  collaborationQuestions: (id: string) => request<{ items: BotCollaborationQuestion[] }>('GET', path(`${collaborationPath(id)}/questions`)),
  openQuestions: () => request<{ items: BotCollaborationQuestion[] }>('GET', path('bot/questions', { status: 'open' })),
  conversations: (params?: { cursor?: string; q?: string; include_archived?: '1' }) => request<BotConversationPage>('GET', path('conversations', params)),
  conversation: (id: string) => request<BotConversationDetail>('GET', path(conversationPath(id))),
  messages: (id: string, params?: { before?: string; around?: string; q?: string }) => request<BotMessagesPage>('GET', path(`${conversationPath(id)}/messages`, params)),
  send: (id: string, body: BotSend) => request<BotAccepted>('POST', path(`${conversationPath(id)}/messages`), body),
  retryMessage: (id: string, message: string, turn_no: number) => request<{ turn_no: number }>('POST',
    path(`${conversationPath(id)}/messages/${encodeURIComponent(message)}/retry`), { turn_no }),
  read: (id: string, through_seq: number) => request<Watermark & { conversation_id: string; read_seq: number; unread_count: number }>('POST', path(`${conversationPath(id)}/read`), { through_seq }),
  bots: (includeArchived = false) => request<Watermark & { bots: Bot[] }>('GET', path('bots', { include_archived: includeArchived ? '1' : undefined })),
  bot: (id: string) => request<Watermark & { bot: Bot }>('GET', path(botPath(id))),
  updateBot: (id: string, body: Pick<Bot, 'profile_version'> & Partial<Pick<Bot, 'name' | 'avatar' | 'persona'>>) =>
    request<Watermark & { bot: Bot }>('PATCH', path(botPath(id)), body),
  permissions: (id: string) => request<Watermark & { permissions: BotPermissions }>('GET', path(`${botPath(id)}/permissions`)),
  updatePermissions: (id: string, body: { version: number; changes: { auto_merge: boolean } }) =>
    request<Watermark & { permissions: BotPermissions }>('PATCH', path(`${botPath(id)}/permissions`), body),
  team: (id: string, includeFinished = false) => request<Watermark & BotTeamState>('GET', path(`${botPath(id)}/team`, { include_finished: includeFinished ? '1' : undefined })),
  quotaPools: () => request<BotQuotaPage>('GET', path('quota-pools')),
  updateQuotaPool: (id: string, body: Pick<BotQuotaPool, 'config_version' | 'configured_limit'>) =>
    request<unknown>('PATCH', path(`quota-pools/${encodeURIComponent(id)}`), body),
  workWarnings: (id: string, params?: { cursor?: string; limit?: string; active?: '1' }) => request<BotWarningPage>('GET', path(`${botPath(id)}/work-warnings`, params)),
  memories: (id: string, params?: { limit?: string; cursor?: string }) => request<BotMemoryPage>('GET', path(`${botPath(id)}/memories`, params)),
  retryInstall: (source: string, revision: number) => request<{ installed: boolean }>('POST',
    path(`helper-install-todos/${encodeURIComponent(source)}/retry`), { revision }),
  todos: (params?: { cursor?: string; kind?: BotTodoKind; bot_id?: string }) => request<BotTodoPage>('GET', path('todos', params)),
}
