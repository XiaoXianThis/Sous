import { createContext, useContext, useRef, useState, type ReactNode } from 'react'
import { ApiError } from '../lib/api'
import type { BotMergeTodo } from '../lib/bot-api'
import { botSession } from '../lib/bot-session'
import { helperApi, refreshHelper, type ReviewRetryPin } from '../lib/helper-tasks'

interface ReviewRequest {
  pin: ReviewRetryPin
  state: 'pending' | 'stale' | 'error'
  message?: string
}

// Rows and their open details share a single request per displayed candidate.
// A 202 never replaces the projection; its old pin remains locked until the
// server removes the todo or supplies a different failure generation.
function useReviewRequests() {
  const current = useRef<Record<string, ReviewRequest>>({})
  const [requests, setRequests] = useState(current.current)
  function update(id: string, request: ReviewRequest) {
    current.current = { ...current.current, [id]: request }
    setRequests(current.current)
  }
  async function submit(id: string, pin: ReviewRetryPin) {
    const existing = current.current[id]
    if (existing && samePin(existing.pin, pin) && existing.state !== 'error') return
    const pending: ReviewRequest = { pin, state: 'pending' }
    update(id, pending)
    try {
      await helperApi.retryReview(id, pin)
    } catch (e) {
      if (current.current[id] === pending) {
        if (e instanceof ApiError && e.status === 409) {
          update(id, { pin, state: 'stale', message: e.message })
        } else {
          update(id, { pin, state: 'error', message: (e as Error).message || '重新审查未受理，请重试。' })
          return
        }
      }
    }
    // Keep the selected view. HTTP and WS only invalidate authoritative data.
    await Promise.allSettled([botSession.todos(false, true), refreshHelper(id)])
  }
  return { requests, submit }
}

const ReviewRequests = createContext<ReturnType<typeof useReviewRequests> | null>(null)

export function RetryReviewScope({ children }: { children: ReactNode }) {
  const value = useReviewRequests()
  return <ReviewRequests.Provider value={value}>{children}</ReviewRequests.Provider>
}

// The backend uses the same queue phases for ordinary delivery and re-review.
// Only a locally tracked request gives those phases the re-review label.
export function useReviewRetryRequested(id?: string) {
  const requests = useContext(ReviewRequests)
  return !!id && requests?.requests[id]?.state === 'pending'
}

const samePin = (a: ReviewRetryPin, b: ReviewRetryPin) =>
  a.candidate_rev === b.candidate_rev && a.candidate_oid === b.candidate_oid && a.failure_generation === b.failure_generation

function retryPin(candidate?: BotMergeTodo): ReviewRetryPin | undefined {
  if (candidate?.reason !== 'review_failed') return
  const { candidate_rev, candidate_oid, failure_generation } = candidate
  if (typeof candidate_rev !== 'number' || !Number.isSafeInteger(candidate_rev) || candidate_rev <= 0 ||
      candidate_rev !== candidate.revision || typeof candidate_oid !== 'string' || !/^(?:[a-f\d]{40}|[a-f\d]{64})$/i.test(candidate_oid) ||
      typeof failure_generation !== 'number' || !Number.isSafeInteger(failure_generation) || failure_generation <= 0) return
  return { candidate_rev, candidate_oid, failure_generation }
}

export default function RetryReviewAction({ candidate, row = false, disabled = false }: { candidate?: BotMergeTodo; row?: boolean; disabled?: boolean }) {
  const requests = useContext(ReviewRequests)
  const pin = retryPin(candidate)
  if (!candidate || !pin || !requests) return null
  const id = candidate.task_id
  const entry = requests.requests[id]
  const state = entry && samePin(entry.pin, pin) ? entry : undefined
  return <>
    <button type="button" className={`bc-btn${row ? ' bc-todo-action' : ''}`} disabled={disabled || state?.state === 'pending' || state?.state === 'stale'}
      onClick={() => void requests.submit(id, pin)}>{state?.state === 'pending' ? '正在重新审查…' : '重新审查'}</button>
    {state?.message && <p className="bc-fine" role="alert">{state.message}</p>}
  </>
}
