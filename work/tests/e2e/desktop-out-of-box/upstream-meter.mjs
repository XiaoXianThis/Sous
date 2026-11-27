import { trackUpstream } from './upstream-evidence.mjs'

// Forward one reserved model request and settle its evidence exactly once: the
// upstream status, or why none arrived. A stream cut after the status is counted
// beside it, so a cancelled answer never reads as a clean 200.
export function forwardUpstream({ req, res, summary, target, headers, request, signal,
  stopOn5xx = false, onStop = () => {}, onClose = () => {}, timeoutMs = 120000 }) {
  const observation = trackUpstream(summary)
  let timedOut = false, downstreamClosed = false
  const cut = reason => { if (!res.writableFinished) observation.interrupted(reason) }
  const up = request(target, { method: req.method, headers, signal }, response => {
    const status = observation.status(response.statusCode)
    if (status === null) {
      observation.noStatus('request_error')
      summary.transport.request_error++
      response.on('error', () => {})
      response.destroy()
      res.writeHead(502).end()
      return
    }
    if (stopOn5xx && status >= 500 && status <= 599) {
      response.on('error', () => {})
      res.writeHead(status).end()
      onStop(status)
      return
    }
    if (status >= 300 && status < 400) {
      response.resume()
      res.writeHead(502).end()
      return
    }
    response.on('error', () => {
      if (!downstreamClosed && !timedOut) {
        summary.transport.response_error++
        cut('response_error')
      }
      res.destroy()
    })
    res.writeHead(response.statusCode, {
      'content-type': response.headers['content-type'] ?? 'application/octet-stream',
      ...(response.headers['retry-after'] ? { 'retry-after': response.headers['retry-after'] } : {}),
    })
    response.pipe(res)
  })
  up.setTimeout(timeoutMs, () => {
    timedOut = true
    observation.noStatus('request_timeout')
    cut('request_timeout')
    summary.transport.request_timeout++
    up.destroy()
  })
  up.on('error', () => {
    if (signal?.aborted) {
      observation.noStatus('upstream_stopped')
      cut('upstream_stopped')
    } else if (!downstreamClosed && !timedOut) {
      observation.noStatus('request_error')
      summary.transport.request_error++
    }
    if (res.headersSent) res.destroy(); else res.writeHead(502).end()
  })
  // Hub shutdown, a cancelled turn and meter close all end here: before headers
  // this is the only event the request ever gets.
  const closeDownstream = () => {
    if (downstreamClosed) return
    downstreamClosed = true
    const reason = signal?.aborted ? 'upstream_stopped' : 'downstream_cancelled'
    observation.noStatus(reason)
    cut(reason)
    onClose()
    up.destroy()
  }
  req.on('error', closeDownstream)
  res.on('close', closeDownstream)
  req.pipe(up)
}
