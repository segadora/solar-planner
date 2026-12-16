import { useCallback, useEffect, useState, type FocusEvent } from 'react'

// A live value the server polls and pushes over a WebSocket (live.Poller in
// Go): the inverter settings page's settings and raw registers. The socket
// reconnects with backoff; an error message keeps the last data.

export type FeedState = 'connecting' | 'live' | 'error'

type FeedMessage<T> = { type: 'data'; at: number; data: T } | { type: 'error'; at: number; error: string }

export function useLiveFeed<T>(path: string) {
  const [data, setData] = useState<T>()
  const [error, setError] = useState<string>()
  const [state, setState] = useState<FeedState>('connecting')
  const [at, setAt] = useState<number>()

  useEffect(() => {
    let closed = false
    let backoff = 1000
    let timer: ReturnType<typeof setTimeout> | undefined
    let ws: WebSocket | null = null

    const connect = () => {
      setState('connecting')
      const proto = location.protocol === 'https:' ? 'wss' : 'ws'
      const sock = new WebSocket(`${proto}://${location.host}/api${path}`)
      ws = sock
      sock.onmessage = (ev: MessageEvent) => {
        let m: FeedMessage<T>
        try {
          m = JSON.parse(String(ev.data))
        } catch {
          return
        }
        setAt(m.at)
        if (m.type === 'data') {
          backoff = 1000
          setData(m.data)
          setError(undefined)
          setState('live')
        } else if (m.type === 'error') {
          setError(m.error)
          setState('error')
        }
      }
      sock.onclose = () => {
        if (closed) return
        setState('connecting')
        timer = setTimeout(connect, backoff)
        backoff = Math.min(backoff * 2, 30000)
      }
    }
    connect()
    return () => {
      closed = true
      clearTimeout(timer)
      ws?.close()
    }
  }, [path])

  return { data, error, state, at }
}

// How long a saved field waits for the inverter to show the new value before
// it follows the live value again (a read-back that never changes).
const SAVE_HOLD_MS = 15000

/**
 * An editor's draft of a live value. The draft follows the live value until
 * the user takes the field — focuses it or edits it — and from then on is
 * theirs: live updates don't overwrite it until it is saved or cancelled.
 * After a save the draft is held until the live value changes (the write's
 * read comes in), so it doesn't flick back to the old value meanwhile.
 */
export function useHeldDraft<T>(live: T, same: (a: T, b: T) => boolean = Object.is) {
  const [draft, setDraft] = useState(live)
  const [dirty, setDirty] = useState(false)
  const [focused, setFocused] = useState(false)
  // The live value when a save went through; held until it changes.
  const [awaiting, setAwaiting] = useState<{ v: T } | null>(null)

  useEffect(() => {
    if (awaiting && !same(live, awaiting.v)) setAwaiting(null)
  }, [live, awaiting, same])
  useEffect(() => {
    if (!awaiting) return
    const id = setTimeout(() => setAwaiting(null), SAVE_HOLD_MS)
    return () => clearTimeout(id)
  }, [awaiting])

  const held = dirty || focused || awaiting !== null
  useEffect(() => {
    if (!held) setDraft(live)
  }, [live, held])

  const edit = useCallback((v: T) => {
    setDraft(v)
    setDirty(true)
  }, [])
  const cancel = useCallback(() => {
    setDirty(false)
    setDraft(live)
  }, [live])
  const saved = useCallback(() => {
    setDirty(false)
    setAwaiting({ v: live })
  }, [live])
  const focusProps = {
    onFocus: () => setFocused(true),
    onBlur: (e: FocusEvent<HTMLElement>) => {
      if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setFocused(false)
    },
  }
  return { draft, dirty, saving: awaiting !== null, edit, cancel, saved, focusProps }
}
