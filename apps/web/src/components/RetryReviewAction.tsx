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
  const active = useRef(new Set<string>())
  const [inFlight, setInFlight] = useState<ReadonlySet<string>>(active.current)
  function acquire(id: string, revision: number) {
    const key = candidateKey(id, revision)
    if (active.current.has(key)) return
    active.current = new Set(active.current).add(key)
    setInFlight(active.current)
    return () => {
      const next = new Set(active.current)
      next.delete(key)
      active.current = next
      setInFlight(next)
    }
  }
  function update(id: string, request: ReviewRequest) {
    current.current = { ...current.current, [id]: request }
    setRequests(current.current)
  }
  async function submit(id: string, pin: ReviewRetryPin) {
    const existing = current.current[id]
    if (existing && samePin(existing.pin, pin) && existing.state !== 'error') return
    const release = acquire(id, pin.candidate_rev)
    if (!release) return
    const pending: ReviewRequest = { pin, state: 'pending' }
    update(id, pending)
    try {
      let failure: ReviewRequest | undefined
      try {
        await helperApi.retryReview(id, pin)
      } catch (e) {
        failure = e instanceof ApiError && e.status === 409
          ? { pin, state: 'stale', message: e.message }
          : { pin, state: 'error', message: e instanceof Error && e.message ? e.message : '重新审查请求未确认，请重试。' }
      }
      // A missing response does not prove the Hub rejected the request.
      // Only an authoritative read can replace or remove the existing todo.
      await Promise.allSettled([botSession.todos(false, true), refreshHelper(id)])
      if (failure && current.current[id] === pending) update(id, failure)
    } finally { release() }
  }
  return { requests, submit, inFlight, acquire }
}

const candidateKey = (id: string, revision: number) => JSON.stringify([id, revision])

const ReviewRequests = createContext<ReturnType<typeof useReviewRequests> | null>(null)

export function RetryReviewScope({ children }: { children: ReactNode }) {
  const value = useReviewRequests()
  return <ReviewRequests.Provider value={value}>{children}</ReviewRequests.Provider>
}

// Serialize candidate mutations through their first authoritative refresh.
// A 202 also keeps its exact retry pin disabled until the projection changes.
export function useCandidateMutation(id: string, revision: number) {
  const requests = useContext(ReviewRequests)
  const standalone = useRef(false)
  return {
    inFlight: requests?.inFlight.has(candidateKey(id, revision)) ?? standalone.current,
    acquire: () => {
      if (requests) return requests.acquire(id, revision)
      if (standalone.current) return
      standalone.current = true
      return () => { standalone.current = false }
    },
  }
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

export default function RetryReviewAction({ candidate, row = false }: { candidate?: BotMergeTodo; row?: boolean }) {
  const requests = useContext(ReviewRequests)
  const pin = retryPin(candidate)
  if (!candidate || !pin || !requests) return null
  const id = candidate.task_id
  const entry = requests.requests[id]
  const state = entry && samePin(entry.pin, pin) ? entry : undefined
  return <>
    <button type="button" className={`bc-btn${row ? ' bc-todo-action' : ''}`} disabled={requests.inFlight.has(candidateKey(id, pin.candidate_rev)) || state?.state === 'pending' || state?.state === 'stale'}
      onClick={() => void requests.submit(id, pin)}>{state?.state === 'pending' ? '正在重新审查…' : '重新审查'}</button>
    {state?.message && <p className="bc-fine" role="alert">{state.message}</p>}
  </>
}
