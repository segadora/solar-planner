import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { RecordingCard } from './RecordingCard'
import { bytes, recorderHealth } from '@/lib/recorder'
import type { RecorderStatus } from '@/types/api'

vi.mock('@/lib/app-state', () => ({ useAppState: () => ({ refresh: () => {}, app: undefined }) }))

const now = Date.parse('2026-11-23T12:00:00Z')

const status = (over: Partial<RecorderStatus> = {}): RecorderStatus => ({
  available: true,
  state: {
    source: 'growatt',
    connected: true,
    phase: 'running',
    last_reading: new Date(now - 5_000).toISOString(),
    last_error: '',
    started_at: '2026-11-20T08:00:00Z',
  },
  metric_count: 42,
  db_bytes: 3 * 1024 * 1024,
  wal_bytes: 1024 * 1024,
  samples: { from: '2026-11-10T00:00:00Z', to: new Date(now - 5_000).toISOString() },
  stats_at: null,
  estimated_bytes: null,
  growth_per_year_bytes: null,
  retention: { recent_days: 14, archive_days: 0, minute_days: 365 },
  now: new Date(now).toISOString(),
  ...over,
})

// The form's Field labels are not tied to their inputs, so look them up by name.
const input = (name: string) => document.querySelector(`[name="${name}"]`) as HTMLInputElement & HTMLSelectElement
const field = (name: string) => waitFor(() => expect(input(name)).toBeTruthy()).then(() => input(name))

const json = (body: unknown, status = 200) =>
  Promise.resolve(new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } }))

let posts: { path: string; body: URLSearchParams }[]
let current: RecorderStatus

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['Date'] })
  vi.setSystemTime(now)
  posts = []
  current = status()
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'http://localhost')
      if (url.pathname === '/api/recorder' && !init?.method) return json(current)
      if (url.pathname === '/api/recorder/settings' && init?.method === 'POST') {
        posts.push({ path: url.pathname, body: new URLSearchParams(String(init.body)) })
        return json({ ok: true })
      }
      return json({})
    }),
  )
})

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

describe('Retention card', () => {
  it('shows the recorder status, disk use and retention', async () => {
    render(<RecordingCard />)
    expect(await screen.findByText('Retention')).toBeTruthy()
    expect(await screen.findByText('connected')).toBeTruthy()
    expect(screen.getByText('Source').nextElementSibling?.textContent).toBe('Growatt Modbus')
    expect(screen.getByText('4.0 MB')).toBeTruthy() // db + wal
    expect(screen.getByText('Recorded values (topics)').nextElementSibling?.textContent).toBe('42')
    expect((input('recent_days') as HTMLInputElement).value).toBe('14')
    expect((input('minute_days') as HTMLInputElement).value).toBe('365')
  })

  it('keeps the last reading current while the page stays open', async () => {
    vi.useFakeTimers({ toFake: ['Date', 'setInterval', 'clearInterval'] })
    vi.setSystemTime(now)
    const { rerender } = render(<RecordingCard />)
    expect(await screen.findByText('connected')).toBeTruthy()
    // Three minutes on the page, the recorder reading every second meanwhile.
    for (let s = 1; s <= 180; s++) {
      current = status()
      current.state!.last_reading = new Date(now + s * 1000 - 2_000).toISOString()
      await act(async () => {
        vi.advanceTimersByTime(1000)
      })
    }
    rerender(<RecordingCard />) // the Settings page re-renders on its live feed
    expect(screen.queryByText(/no reading for over 2 minutes/)).toBeNull()
    expect(document.querySelector('[data-health]')?.getAttribute('data-health')).toBe('ok')
  })

  it('says so when the recorder has not run', async () => {
    current = status({ available: false, state: null, samples: undefined, db_bytes: 0, wal_bytes: 0, metric_count: 0 })
    render(<RecordingCard />)
    expect(await screen.findAllByText(/not running|has not written raw\.db/)).not.toHaveLength(0)
  })

  it('saves the retention', async () => {
    render(<RecordingCard />)
    const recent = (await field('recent_days')) as HTMLInputElement
    fireEvent.change(recent, { target: { value: '30' } })
    fireEvent.change(input('archive_days'), { target: { value: '0' } })
    fireEvent.click(screen.getByRole('button', { name: 'Save recording settings' }))

    await waitFor(() => expect(posts).toHaveLength(1))
    const b = posts[0].body
    expect(b.get('recent_days')).toBe('30')
    expect(b.get('archive_days')).toBe('0')
    expect(b.get('minute_days')).toBe('365')
    expect(b.has('history_source')).toBe(false)
    expect(await screen.findByText('Saved')).toBeTruthy()
  })

  it('shows the server error when the settings are refused', async () => {
    ;(fetch as ReturnType<typeof vi.fn>).mockImplementation((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'http://localhost')
      if (init?.method === 'POST') return json({ error: 'recent_days must be at least 1' }, 400)
      return json(url.pathname === '/api/recorder' ? current : {})
    })
    render(<RecordingCard />)
    await field('recent_days')
    fireEvent.click(screen.getByRole('button', { name: 'Save recording settings' }))
    expect(await screen.findByText('recent_days must be at least 1')).toBeTruthy()
  })
})

describe('Retention card growth estimate', () => {
  it('says the estimate is not measured yet instead of showing 0', async () => {
    current = status({ growth_per_year_bytes: null })
    render(<RecordingCard />)
    expect(await screen.findByText(/growth has not been measured yet/)).toBeTruthy()
    expect(screen.queryByText(/a year at the current rate/)).toBeNull()
  })

  it('explains a schema without recordings instead of "not running / 0 topics" alone', async () => {
    current = status({ available: true, state: null, samples: undefined, metric_count: 0, stats_at: null, growth_per_year_bytes: null })
    render(<RecordingCard />)
    expect(await screen.findByText(/nothing has been recorded yet/)).toBeTruthy()
    expect(screen.getByText(/Check the recorder log/)).toBeTruthy()
  })

  it('says what keeping everything costs a year', async () => {
    current = status({ growth_per_year_bytes: 3 * 1024 * 1024 * 1024 })
    render(<RecordingCard />)
    expect(await screen.findByText('Tiers kept forever grow by about 3.0 GB a year at the current rate.')).toBeTruthy()
  })

  it('shows no estimate when nothing grows without bound', async () => {
    current = status({ growth_per_year_bytes: 0 })
    render(<RecordingCard />)
    await screen.findByText('connected')
    expect(screen.queryByText(/a year at the current rate/)).toBeNull()
  })

  it('shows what is wrong with the saved settings or the recording', async () => {
    current = status({ settings_error: 'The saved recording settings could not be read; the defaults are shown and the web log has the reason.', note: "The recorded data could not be read; the web log has the reason." })
    render(<RecordingCard />)
    expect(await screen.findByText(/saved recording settings could not be read; the defaults are shown/)).toBeTruthy()
    expect(screen.getByText(/data could not be read; the web log has the reason/)).toBeTruthy()
  })
})

describe('Data recording card when the status cannot be read', () => {
  const failStatus = () =>
    (fetch as ReturnType<typeof vi.fn>).mockImplementation((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'http://localhost')
      if (url.pathname === '/api/recorder' && !init?.method) return Promise.reject(new Error('network down'))
      if (init?.method === 'POST') {
        posts.push({ path: url.pathname, body: new URLSearchParams(String(init.body)) })
        return json({ ok: true })
      }
      return json({})
    })

  it('shows the note above a form that still saves', async () => {
    failStatus()
    render(<RecordingCard />)
    expect(await screen.findByText(/Recorder status could not be read: network down/)).toBeTruthy()
    const recent = (await field('recent_days')) as HTMLInputElement
    expect(recent.value).toBe('14') // the defaults
    expect(screen.queryByText('Recorder')).toBeNull() // no status rows without a status

    fireEvent.change(recent, { target: { value: '21' } })
    fireEvent.click(screen.getByRole('button', { name: 'Save recording settings' }))
    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0].body.get('recent_days')).toBe('21')
    expect(posts[0].body.get('minute_days')).toBe('0')
  })
})

describe('bytes', () => {
  it('has the boundaries right', () => {
    expect(bytes(0)).toBe('0 B')
    expect(bytes(1023)).toBe('1023 B')
    expect(bytes(1024)).toBe('1.0 KB')
    expect(bytes(10 * 1024)).toBe('10 KB')
    expect(bytes(1024 * 1024 - 1)).toBe('1.0 MB') // not "1024 KB"
    expect(bytes(1024 ** 2)).toBe('1.0 MB')
    expect(bytes(1024 ** 3)).toBe('1.0 GB')
    expect(bytes(1024 ** 4)).toBe('1.0 TB')
    expect(bytes(1024 ** 4 - 1)).toBe('1.0 TB')
    expect(bytes(5000 * 1024 ** 4)).toBe('5000 TB') // beyond the last unit it stays TB
  })
})

describe('Data recording card phases', () => {
  const badge = async (text: string) => (await screen.findByText(text)).closest('[data-health]')?.getAttribute('data-health')

  it('shows waiting as amber with a plain sentence, not as an error', async () => {
    current = status({ state: { ...status().state!, connected: false, phase: 'waiting', last_reading: '0001-01-01T00:00:00Z' } })
    render(<RecordingCard />)
    expect(await badge('waiting')).toBe('late')
    expect(screen.getByText('Waiting for the inverter to be set up under Connections')).toBeTruthy()
    expect(screen.queryByText('Last error')).toBeNull()
  })

  it('shows stalled as amber', async () => {
    current = status({ state: { ...status().state!, phase: 'stalled', last_error: 'no readings from the inverter for 2m' } })
    render(<RecordingCard />)
    expect(await badge('stalled')).toBe('late')
    expect(screen.getByText('The inverter has sent nothing for 2 minutes')).toBeTruthy()
  })

  it('shows an error as red with its text', async () => {
    current = status({ state: { ...status().state!, connected: false, phase: 'error', last_error: 'connection refused' } })
    render(<RecordingCard />)
    expect(await badge('error')).toBe('failed')
    expect(screen.getByText('connection refused')).toBeTruthy()
  })

  it('shows running as green', async () => {
    render(<RecordingCard />)
    expect(await badge('connected')).toBe('ok')
  })
})

describe('recorderHealth', () => {
  it('is amber while waiting or stalled and red on an error', () => {
    const with_ = (phase: 'running' | 'waiting' | 'stalled' | 'error', connected = true) =>
      status({ state: { ...status().state!, phase, connected } })
    expect(recorderHealth(with_('waiting', false), now)).toBe('late')
    expect(recorderHealth(with_('stalled'), now + 600_000)).toBe('late')
    expect(recorderHealth(with_('error', false), now)).toBe('failed')
    expect(recorderHealth(with_('running'), now)).toBe('ok')
  })

  it('is red when disconnected or silent for over 2 minutes', () => {
    expect(recorderHealth(status(), now)).toBe('ok')
    expect(recorderHealth(status({ state: { ...status().state!, connected: false } }), now)).toBe('failed')
    expect(recorderHealth(status(), now + 116_000)).toBe('failed')
    expect(recorderHealth(status(), now + 114_000)).toBe('ok')
    expect(recorderHealth(status({ available: false, state: null }), now)).toBe('late')
  })
})
