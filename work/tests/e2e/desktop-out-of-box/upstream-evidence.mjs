import { createHash } from 'node:crypto'

// Report every reservation once, even when Hub shutdown cancels a request
// before the upstream sends headers. Never invent an upstream HTTP status.
// A stream cut after its status keeps that status and is also counted in
// interrupted_after_status, so a partial answer never reads as a clean one.
export function upstreamEvidence() {
  return { status: {}, without_status: {}, interrupted_after_status: {},
    transport: { request_error: 0, request_timeout: 0, response_error: 0 } }
}

function increment(counts, key) { counts[key] = (counts[key] ?? 0) + 1 }

export function trackUpstream(summary) {
  let settled = false, answered = false, interrupted = false
  return {
    status(code) {
      if (settled || !Number.isInteger(code) || code < 100 || code > 599) return null
      settled = true
      answered = true
      increment(summary.status, code)
      return code
    },
    noStatus(reason) {
      if (settled) return
      settled = true
      increment(summary.without_status, reason)
    },
    interrupted(reason) {
      if (!answered || interrupted) return
      interrupted = true
      increment(summary.interrupted_after_status, reason)
    },
  }
}

const firstPartyTools = new Set(`send ask reply delegate thread_read thread_search stay_silent current_time project_list topic_list topic_get plan_get memory_search memory_save memory_forget topic_create topic_update topic_link topic_close topic_post plan_draft plan_revise plan_submit plan_start steer stop order_delivery handoff`.split(' '))

// Hash the exact bytes passing through the meter. Keep only a bounded in-memory
// window for the tool list; arbitrary names and all argument values stay private.
export function requestEvidence(maxBytes = 256 * 1024) {
  const hash = createHash('sha256')
  let bytes = 0, chunks = [], ended = false
  return {
    push(chunk) {
      if (ended) return
      bytes += chunk.length
      hash.update(chunk)
      if (bytes <= maxBytes) chunks.push(chunk)
      else chunks = []
    },
    finish(complete) {
      if (ended) return null
      ended = true
      let tools = [], otherTools = 0
      const toolListAvailable = complete && bytes <= maxBytes && (() => {
        try {
          const input = JSON.parse(Buffer.concat(chunks).toString('utf8'))
          if (!Array.isArray(input?.tools)) return false
          tools = input.tools.map(tool => tool?.name).filter(name => firstPartyTools.has(name))
          otherTools = input.tools.length - tools.length
          return true
        } catch { return false }
      })()
      chunks = []
      return { body_bytes: bytes, body_sha256: hash.digest('hex'), complete, tool_list_available: toolListAvailable,
        ...(toolListAvailable ? { tools, other_tools: otherTools } : {}) }
    },
  }
}
