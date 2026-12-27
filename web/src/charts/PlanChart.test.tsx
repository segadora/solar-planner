import { cloneElement, type ReactElement } from 'react'
import { describe, expect, it, vi } from 'vitest'
import { render } from '@testing-library/react'
import PlanChart from './PlanChart'
import type { PlanData, PlanPoint } from '@/types'

// jsdom has no layout, so ResponsiveContainer would measure 0×0 and draw
// nothing: give the chart a fixed size instead.
vi.mock('recharts', async (orig) => {
  const mod = await orig<typeof import('recharts')>()
  return {
    ...mod,
    ResponsiveContainer: ({ children }: { children: ReactElement<{ width?: number; height?: number }> }) =>
      cloneElement(children, { width: 800, height: 300 }),
  }
})

const Q = 15 * 60 * 1000

// Three hours of 15 min rows: measured SOC only in some half hours (an hourly,
// gappy history like the recorder's), then the plan from "now".
function sparseDay(): PlanData {
  const start = Date.UTC(2026, 10, 25, 6, 0)
  const now = start + 2 * 60 * 60 * 1000
  const measured: Record<number, number> = { 0: 50, 1: 50, 4: 48, 5: 48, 7: 45 } // rows with a reading
  const points: PlanPoint[] = []
  for (let i = 0; i < 12; i++) {
    const t = start + i * Q
    const p: PlanPoint = { t, end: t + Q, mode: 'Load first', modeClass: 'loadfirst', buy: 1, sell: 0.5 } as PlanPoint
    if (measured[i] !== undefined) p.actualSoc = measured[i]
    if (t >= now) p.soc = 44 - (i - 8)
    if (t === now) p.actualSoc = 44 // the live SOC at the plan start
    points.push(p)
  }
  return { start, end: start + 12 * Q, now, points, blocks: [], maxPrice: 1 } as unknown as PlanData
}

// The number of separate pieces an SVG path is drawn in: one per move-to.
const pieces = (d: string | null) => (d?.match(/M/g) ?? []).length

describe('PlanChart battery line', () => {
  it('draws the measured SOC as one line across missing readings, up to now', () => {
    const { container } = render(<PlanChart data={sparseDay()} />)
    const lines = Array.from(container.querySelectorAll('.recharts-line-curve'))
    expect(lines.length).toBe(2) // planned and measured
    for (const l of lines) expect(pieces(l.getAttribute('d'))).toBe(1)
  })
})

// A 48 hour plan made in the evening: from midnight today to the evening of the
// day after tomorrow, with forecast prices on the last day.
function threeDays(): PlanData {
  const start = new Date(2026, 10, 25).getTime()
  const now = new Date(2026, 10, 25, 20).getTime()
  const end = new Date(2026, 10, 27, 20).getTime()
  const forecastFrom = new Date(2026, 10, 27).getTime()
  const points: PlanPoint[] = []
  for (let t = start; t < end; t += Q) {
    const p = { t, end: t + Q, mode: 'Load first', modeClass: 'loadfirst', buy: 1, sell: 0.5, forecast: t >= forecastFrom } as PlanPoint
    if (t >= now) p.soc = 90 - (80 * (t - now)) / (end - now)
    points.push(p)
  }
  return { start, end, now, forecastFrom, points, blocks: [], maxPrice: 1 } as unknown as PlanData
}

const tickLabels = (c: HTMLElement) =>
  Array.from(c.querySelectorAll('.recharts-xAxis-tick-labels .recharts-cartesian-axis-tick-value')).map((e) => e.textContent)

describe('PlanChart over a plan of three days', () => {
  it('shows the battery line up to the end of the plan without dragging', () => {
    const { container } = render(<PlanChart data={threeDays()} />)
    const d = container.querySelector('.recharts-line-curve')?.getAttribute('d') ?? ''
    const xs = Array.from(d.matchAll(/(-?[\d.]+),-?[\d.]+/g)).map((m) => Number(m[1]))
    // The plot is 800 px less the axes (40 + 48).
    expect(Math.max(...xs)).toBeGreaterThan(740)
    expect(Math.max(...xs)).toBeLessThanOrEqual(752)
  })

  it('separates every day', () => {
    const { container } = render(<PlanChart data={threeDays()} />)
    expect(container.querySelectorAll('.day-break line').length).toBe(2)
  })

  it('puts the time labels 12 hours apart, so they fit on a phone', () => {
    const { container } = render(<PlanChart data={threeDays()} />)
    expect(tickLabels(container)).toHaveLength(4) // midnight and noon, twice
  })

  it('explains the faded forecast prices', () => {
    const { getByText } = render(<PlanChart data={threeDays()} />)
    expect(getByText(/forecast price|prognosepris/)).toBeTruthy()
  })
})
