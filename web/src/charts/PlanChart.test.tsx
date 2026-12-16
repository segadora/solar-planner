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
