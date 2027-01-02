import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, render, screen } from '@testing-library/react'
import { RecorderRow } from './RecorderRow'
import type { RecorderStatus } from '@/types/api'

const now = Date.parse('2026-11-23T12:00:00Z')

const status = (over: Partial<RecorderStatus> = {}, state: Partial<NonNullable<RecorderStatus['state']>> = {}): RecorderStatus => ({
  available: true,
  state: {
    source: 'growatt',
    connected: true,
    phase: 'running',
    last_reading: new Date(now - 5_000).toISOString(),
    last_error: '',
    started_at: '2026-11-20T08:00:00Z',
    ...state,
  },
  metric_count: 5,
  db_bytes: 1024,
  wal_bytes: 0,
  stats_at: null,
  estimated_bytes: null,
  growth_per_year_bytes: null,
  retention: { recent_days: 14, archive_days: 0, minute_days: 0 },
  now: new Date(now).toISOString(),
  ...over,
})

let current: RecorderStatus

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['Date'] })
  vi.setSystemTime(now)
  current = status()
  vi.stubGlobal(
    'fetch',
    vi.fn(() => Promise.resolve(new Response(JSON.stringify(current), { status: 200, headers: { 'Content-Type': 'application/json' } }))),
  )
})

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

const dot = async () => (await screen.findByTestId('recorder-dot')).getAttribute('data-state')

describe('RecorderRow', () => {
  it('is green while readings arrive', async () => {
    render(<RecorderRow />)
    expect(await dot()).toBe('ok')
    expect(screen.queryByText(/Waiting for the inverter|not running/)).toBeNull()
  })

  it('stays green on an open page while readings arrive', async () => {
    vi.useFakeTimers({ toFake: ['Date', 'setInterval', 'clearInterval'] })
    vi.setSystemTime(now)
    const { rerender } = render(<RecorderRow />)
    expect(await dot()).toBe('ok')
    for (let s = 1; s <= 180; s++) {
      current = status({}, { last_reading: new Date(now + s * 1000 - 2_000).toISOString() })
      await act(async () => {
        vi.advanceTimersByTime(1000)
      })
    }
    rerender(<RecorderRow />)
    expect(await dot()).toBe('ok')
  })

  it('is amber, with a plain sentence, while it waits for the inverter to be set up', async () => {
    current = status({}, { connected: false, phase: 'waiting', last_reading: '0001-01-01T00:00:00Z' })
    render(<RecorderRow />)
    expect(await dot()).toBe('late')
    expect(screen.getByText(/Waiting for the inverter to be set up under Connections/)).toBeTruthy()
    expect(screen.getByText(/never/)).toBeTruthy()
  })

  it('is amber when the feed is silent', async () => {
    current = status({}, { phase: 'stalled', last_error: 'no readings from the inverter for 2m' })
    render(<RecorderRow />)
    expect(await dot()).toBe('late')
    expect(screen.getByText(/The inverter has sent nothing for 2 minutes/)).toBeTruthy()
  })

  it('is red with the error text when the source failed', async () => {
    current = status({}, { connected: false, phase: 'error', last_error: 'websocket connect: connection refused' })
    render(<RecorderRow />)
    expect(await dot()).toBe('failed')
    expect(screen.getByText('websocket connect: connection refused')).toBeTruthy()
  })

  it('is red when a running recorder stopped reading', async () => {
    current = status({}, { last_reading: new Date(now - 5 * 60_000).toISOString() })
    render(<RecorderRow />)
    expect(await dot()).toBe('failed')
    expect(screen.getByText(/no reading for over 2 minutes/)).toBeTruthy()
  })

  it('is red when the recorder has written nothing, because the planner history reads it', async () => {
    current = status({ available: false, state: null })
    render(<RecorderRow />)
    expect(await dot()).toBe('failed')
    expect(screen.getByText(/has not written anything yet/)).toBeTruthy()
  })

  it('is red, not missing, when the status cannot be read', async () => {
    vi.stubGlobal('fetch', vi.fn(() => Promise.reject(new Error('network down'))))
    render(<RecorderRow />)
    expect(await dot()).toBe('failed')
    expect(screen.getByText('Recorder status could not be read')).toBeTruthy()
  })

  it('is red when the server answers with an error', async () => {
    vi.stubGlobal('fetch', vi.fn(() => Promise.resolve(new Response('boom', { status: 500 }))))
    render(<RecorderRow />)
    expect(await dot()).toBe('failed')
  })
})
