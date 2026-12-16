import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import Inverter from './Inverter'
import type { InverterHistoryData } from '@/types/api'

// Recharts needs real layout and the live feed opens a WebSocket; neither
// matters for what the page shows, so both are stubbed.
vi.mock('../charts/SeriesChart', () => ({
  default: ({ points, unit }: { points: { t: number; v: number }[]; unit: string }) => (
    <div data-testid="series-chart" data-n={String(points.length)} data-unit={unit} />
  ),
}))
vi.mock('@/lib/live', () => ({
  useLive: () => ({ metrics: {}, state: 'off' }),
}))

function data(withTopics: string[]): InverterHistoryData {
  const series: InverterHistoryData['series'] = {}
  for (const topic of withTopics) {
    series[topic] = { unit: 'V', points: [{ t: 0, v: 230 }, { t: 300_000, v: 231 }] }
  }
  return {
    from: '2026-11-24T00:00:00Z',
    to: '2026-11-24T06:00:00Z',
    hours: 6,
    series,
  }
}

let requested: string[]

beforeEach(() => {
  requested = []
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://localhost')
      if (url.pathname === '/api/inverter') {
        const hours = url.searchParams.get('hours') ?? '24'
        requested.push(hours)
        // Only the grid voltages have data in this fixture; every other card
        // must say so instead of drawing an empty graph.
        return Promise.resolve(
          new Response(
            JSON.stringify(data(['inverter_1/grid_voltage', 'inverter_1/grid_voltage_2', 'inverter_1/grid_voltage_3'])),
            {
              headers: { 'Content-Type': 'application/json' },
            },
          ),
        )
      }
      return Promise.resolve(new Response('{}'))
    }),
  )
})

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('Inverter page', () => {
  it('charts the topics with data and says No data on the rest', async () => {
    render(<Inverter />)

    await waitFor(() => expect(requested).toContain('24'))
    const grid = screen.getByText('Grid voltage phase 1').closest('[data-slot="card"]') as HTMLElement
    expect(grid.querySelector('[data-testid="series-chart"]')).not.toBeNull()
    expect(within(grid).queryByText('No data')).toBeNull()

    // The per-phase grid voltages chart like phase 1 does.
    for (const label of ['Grid voltage phase 2', 'Grid voltage phase 3']) {
      const card = screen.getByText(label).closest('[data-slot="card"]') as HTMLElement
      expect(card.querySelector('[data-testid="series-chart"]')).not.toBeNull()
      expect(within(card).queryByText('No data')).toBeNull()
    }

    // A topic without recorded data: no graph, just the note.
    const empty = screen.getByText('Battery current').closest('[data-slot="card"]') as HTMLElement
    expect(empty.querySelector('[data-testid="series-chart"]')).toBeNull()
    expect(within(empty).getByText('No data')).not.toBeNull()

    // Readings the Growatt recorder never stores have no card at all.
    for (const label of ['AC output voltage', 'Inverter temperature', 'Battery temperature', 'Bus voltage']) {
      expect(screen.queryByText(label)).toBeNull()
    }
  })

  it('refetches with the chosen range', async () => {
    render(<Inverter />)

    await waitFor(() => expect(requested).toEqual(['24']))
    fireEvent.click(screen.getByRole('button', { name: '7 d' }))
    await waitFor(() => expect(requested).toEqual(['24', '168']))
    fireEvent.click(screen.getByRole('button', { name: '6 h' }))
    await waitFor(() => expect(requested).toEqual(['24', '168', '6']))
  })
})
