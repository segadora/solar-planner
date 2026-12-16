import { useSyncExternalStore } from 'react'

// Subscribes to the /live WebSocket that relays the recorder's live inverter
// values. Every component shares one connection: it opens with the first
// subscriber and closes when the last one unmounts.

export type Metric = { v: number | string; u: string; t?: number }
export type LiveState = 'connecting' | 'live' | 'error' | 'off'

export type Live = {
  state: LiveState
  error?: string
  metrics: Record<string, Metric>
}

type Message = {
  state?: LiveState
  error?: string
  metrics?: Record<string, Metric>
}

const initial: Live = { state: 'connecting', metrics: {} }
let current: Live = initial
const listeners = new Set<() => void>()
let stop: (() => void) | undefined

function update(next: (prev: Live) => Live) {
  current = next(current)
  listeners.forEach((l) => l())
}

function start(): () => void {
  // A new connection starts from scratch, never from an earlier one's values.
  current = initial
  let closed = false
  let backoff = 1000
  let timer: ReturnType<typeof setTimeout> | undefined
  let ws: WebSocket | null = null

  const connect = () => {
    if (closed) return
    const proto = location.protocol === 'https:' ? 'wss' : 'ws'
    const sock = new WebSocket(`${proto}://${location.host}/live`)
    ws = sock

    sock.onopen = () => {
      backoff = 1000
    }
    sock.onmessage = (ev) => {
      try {
        const msg = JSON.parse(ev.data) as Message
        update((prev) => ({
          state: msg.state ?? prev.state,
          error: msg.error,
          metrics: { ...prev.metrics, ...(msg.metrics ?? {}) },
        }))
      } catch {
        /* ignore malformed frames */
      }
    }
    sock.onerror = () => {
      update((prev) => ({ ...prev, state: 'error' }))
    }
    sock.onclose = () => {
      if (closed) return
      update((prev) => ({ ...prev, state: 'connecting' }))
      timer = setTimeout(connect, backoff)
      backoff = Math.min(backoff * 2, 30000)
    }
  }

  const onVisible = () => {
    if (document.visibilityState === 'visible' && ws?.readyState !== WebSocket.OPEN) {
      // Replace a socket that is closed or stuck connecting (e.g. after a
      // network switch). Detach it first so its own onclose doesn't schedule
      // a second reconnect next to this one.
      const old = ws
      if (old) {
        old.onopen = old.onmessage = old.onerror = old.onclose = null
        old.close()
      }
      clearTimeout(timer)
      backoff = 1000
      connect()
    }
  }
  document.addEventListener('visibilitychange', onVisible)
  connect()

  return () => {
    closed = true
    clearTimeout(timer)
    document.removeEventListener('visibilitychange', onVisible)
    if (ws) {
      // Detach first: a frame queued after close must not refill the store.
      ws.onopen = ws.onmessage = ws.onerror = ws.onclose = null
      ws.close()
    }
    current = initial
  }
}

function subscribe(listener: () => void) {
  listeners.add(listener)
  if (!stop) stop = start()
  return () => {
    listeners.delete(listener)
    if (listeners.size === 0 && stop) {
      stop()
      stop = undefined
    }
  }
}

export function useLive(): Live {
  return useSyncExternalStore(subscribe, () => current)
}
