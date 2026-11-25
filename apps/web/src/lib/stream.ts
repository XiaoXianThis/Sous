// The /ws event stream with automatic reconnect from the last seq.
import type { HubEvent, Me } from './types'
import { workspaceJSON, WorkspaceSocket } from './workspace-transport'

export type StreamStatus = 'connecting' | 'online' | 'offline'

export class EventStream {
  private ws: WorkspaceSocket | null = null
  private retry = 0
  private timer: ReturnType<typeof setTimeout> | null = null
  private stopped = false

  constructor(
    private since: () => number,
    private onEvent: (ev: HubEvent) => void,
    private onStatus: (s: StreamStatus) => void,
    private onUnauthorized: () => void,
  ) {}

  start() {
    this.stopped = false
    this.open()
  }

  stop() {
    this.stopped = true
    if (this.timer) clearTimeout(this.timer)
    this.ws?.close()
  }

  private open() {
    this.onStatus('connecting')
    const ws = new WorkspaceSocket(`/ws?since=${this.since()}`)
    this.ws = ws
    ws.onopen = () => {
      if (this.stopped || this.ws !== ws) return
      this.retry = 0
      this.onStatus('online')
    }
    ws.onmessage = (m) => {
      if (this.stopped || this.ws !== ws) return
      try {
        this.onEvent(JSON.parse(m.data))
      } catch (e) {
        console.error('bad event', e)
      }
    }
    ws.onclose = async () => {
      this.ws = null
      if (this.stopped) return
      this.onStatus('offline')
      // Only an explicit /me response distinguishes an expired session from a stopped Hub.
      const me = await workspaceJSON<Me>('GET', '/api/v1/me', undefined, {}, AbortSignal.timeout(2500)).catch(() => undefined)
      if (this.stopped) return
      if (me?.status === 200 && me.json?.logged_in === false) return this.onUnauthorized()
      const delay = Math.min(30000, 1000 * 2 ** this.retry++)
      this.timer = setTimeout(() => this.open(), delay)
    }
  }
}
