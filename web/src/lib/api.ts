// Thin client for the Go JSON API under /api.

export async function getJSON<T>(path: string, signal?: AbortSignal): Promise<T> {
  const res = await fetch('/api' + path, { signal, headers: { Accept: 'application/json' } })
  if (!res.ok) {
    let msg = `request failed (${res.status})`
    try {
      const body = await res.json()
      if (body?.error) msg = body.error
    } catch {
      /* ignore */
    }
    throw new Error(msg)
  }
  return res.json() as Promise<T>
}

export type PostResult = { ok?: boolean; error?: string; problems?: string[]; otp?: boolean }

/** POST a form-encoded body (the Go handlers read url.Values). */
export async function postForm(path: string, fields: Record<string, string>): Promise<PostResult> {
  const body = new URLSearchParams(fields)
  const res = await fetch('/api' + path, {
    method: 'POST',
    headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
    body,
  })
  let data: PostResult = {}
  try {
    data = await res.json()
  } catch {
    /* ignore */
  }
  if (!res.ok) throw new Error(data.error || `request failed (${res.status})`)
  return data
}
