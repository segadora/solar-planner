import { useCallback, useEffect, useState } from 'react'
import { getJSON } from './api'

// Fetches a page's JSON from the API, with loading/error state and a reload.
// With refreshMs it is fetched again at that interval while mounted, quietly:
// loading stays false and a failed refresh keeps the last data.
export function usePage<T>(path: string, { refreshMs }: { refreshMs?: number } = {}) {
  const [data, setData] = useState<T>()
  const [error, setError] = useState<string>()
  const [loading, setLoading] = useState(true)

  const reload = useCallback(() => {
    const ctrl = new AbortController()
    setLoading(true)
    getJSON<T>(path, ctrl.signal)
      .then((d) => {
        setData(d)
        setError(undefined)
      })
      .catch((e: unknown) => {
        if ((e as Error).name !== 'AbortError') setError((e as Error).message)
      })
      .finally(() => setLoading(false))
    return () => ctrl.abort()
  }, [path])

  useEffect(() => reload(), [reload])

  useEffect(() => {
    if (!refreshMs) return
    let ctrl: AbortController | undefined
    const id = setInterval(() => {
      ctrl?.abort()
      ctrl = new AbortController()
      getJSON<T>(path, ctrl.signal)
        .then((d) => {
          setData(d)
          setError(undefined)
        })
        .catch(() => {})
    }, refreshMs)
    return () => {
      clearInterval(id)
      ctrl?.abort()
    }
  }, [path, refreshMs])

  // A mutation anywhere (e.g. the sidebar override box) asks every page to refetch.
  useEffect(() => {
    const h = () => reload()
    window.addEventListener('app:reload', h)
    return () => window.removeEventListener('app:reload', h)
  }, [reload])

  return { data, error, loading, reload }
}

/** Ask all pages (and the shell) to refetch their data. */
export function reloadAll() {
  window.dispatchEvent(new Event('app:reload'))
}
