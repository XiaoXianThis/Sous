import type { BotMessage, BotTodo } from './bot-api'

export function botResultTaskId(message?: BotMessage, todo?: BotTodo): string | undefined {
  if (todo?.kind === 'blocked_change' && todo.action?.type === 'review_change') return todo.action.object_id
  if (message?.kind === 'report') return message.about.find((item) => item.type === 'task')?.id
}

export const taskOf = (message?: BotMessage) => message?.about.find((item) => item.type === 'task')?.id

const isTaskCard = (message: BotMessage) => message.kind === 'delegate' || message.kind === 'report'

/** Each task has one card, on the first loaded delegate or report about it. */
export function taskAnchors(messages: BotMessage[]) {
  const anchors = new Map<string, string>()
  for (const m of messages) {
    const id = isTaskCard(m) ? taskOf(m) : undefined
    if (id && !anchors.has(id)) anchors.set(id, m.id)
  }
  return anchors
}

/** The anchor to locate when this message is a later card about an anchored task. */
export function taskFollowUp(message: BotMessage | undefined, anchors: Map<string, string>) {
  const id = message && isTaskCard(message) ? taskOf(message) : undefined
  const anchor = id && anchors.get(id)
  return anchor && anchor !== message!.id ? anchor : undefined
}

/** A handoff note reaches the lead as its own message; the handoff row already shows it. */
export function withoutShownHandoffNotes(messages: BotMessage[]) {
  const shown = new Set(messages.flatMap((m) => m.handoff && m.note_id ? [m.note_id] : []))
  return shown.size ? messages.filter((m) => !shown.has(m.id)) : messages
}

/** Core also wakes the lead with a report carrying the review todo's text; the todo already shows it. */
export function withoutShownReviewReports(messages: BotMessage[], todos: BotTodo[]) {
  const pending = new Map(todos.flatMap((t) => t.kind === 'blocked_change' && t.action?.type === 'review_change' && t.message_id ? [[t.action.object_id, t.message_id] as const] : []))
  if (!pending.size) return messages
  const bodies = new Map(messages.map((m) => [m.id, m.body]))
  return messages.filter((m) => {
    const todo = m.kind === 'report' ? pending.get(taskOf(m) ?? '') : undefined
    return !todo || todo === m.id || bodies.get(todo) !== m.body
  })
}

export function latestTaskReport(messages: BotMessage[], id: string) {
  for (let i = messages.length - 1; i >= 0; i--) if (messages[i].kind === 'report' && taskOf(messages[i]) === id) return messages[i]
}

type Line = ['context' | 'removed' | 'added', string]

/** Compare the bounded text previews, keeping unchanged boundaries cheap. */
export function diffLines(before: string, after: string): Line[] {
  const a = before ? before.split('\n') : []
  const b = after ? after.split('\n') : []
  let from = 0, ai = a.length, bi = b.length
  while (from < ai && from < bi && a[from] === b[from]) from++
  while (ai > from && bi > from && a[ai - 1] === b[bi - 1]) { ai--; bi-- }
  const result: Line[] = a.slice(0, from).map((line) => ['context', line])
  const na = ai - from, nb = bi - from
  if (na * nb <= 200_000 && na && nb) {
    const width = nb + 1
    const lcs = new Uint32Array((na + 1) * width)
    for (let i = na - 1; i >= 0; i--) for (let j = nb - 1; j >= 0; j--) {
      const at = i * width + j
      lcs[at] = a[from + i] === b[from + j] ? 1 + lcs[at + width + 1] : Math.max(lcs[at + width], lcs[at + 1])
    }
    let i = 0, j = 0
    while (i < na || j < nb) {
      if (i < na && j < nb && a[from + i] === b[from + j]) {
        result.push(['context', a[from + i++]])
        j++
      } else if (i < na && (j === nb || lcs[(i + 1) * width + j] >= lcs[i * width + j + 1])) result.push(['removed', a[from + i++]])
      else result.push(['added', b[from + j++]])
    }
  } else {
    for (const line of a.slice(from, ai)) result.push(['removed', line])
    for (const line of b.slice(from, bi)) result.push(['added', line])
  }
  for (const line of a.slice(ai)) result.push(['context', line])
  return result
}
