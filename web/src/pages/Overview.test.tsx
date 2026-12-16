import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import Overview from './Overview'
import { dayTime } from '@/lib/format'
import type { Block, OverviewData, Plan, Range, Settings } from '@/types/api'
import type { PlanData, PlanPoint } from '@/types'

// Recharts needs real layout and the live feed opens a WebSocket; neither
// matters to the planner list, so both are stubbed.
vi.mock('../charts/PlanChart', () => ({
  default: ({ data }: { data: PlanData }) => <div data-testid="plan-chart" data-start={String(data.start)} />,
}))
vi.mock('@/lib/live', () => ({
  useLive: () => ({ metrics: {}, state: 'off' }),
}))

const block = (start: string, end: string, mode: number, label: string, rate = 0): Block => ({
  Start: start,
  End: end,
  Mode: mode,
  Label: label,
  Class: '',
  GridKWh: 0,
  SOC0: 50,
  SOC1: 60,
  Rate: rate,
})

// The list the planner card must show: the whole plan over three days, past
// both ends of the chart's two-day window, so a list cut to that window would
// lose rows. The night charge is split where its rate changes, as the
// server's TableBlocks does.
const tableBlocks = [
  block('2026-11-21T13:00:00Z', '2026-11-21T17:00:00Z', 0, 'Load first'),
  block('2026-11-22T01:00:00Z', '2026-11-22T02:30:00Z', 1, 'Battery first', 40),
  block('2026-11-22T02:30:00Z', '2026-11-22T04:00:00Z', 1, 'Battery first', 80),
  block('2026-11-22T16:00:00Z', '2026-11-22T19:00:00Z', 0, 'Load first'),
  block('2026-11-23T02:00:00Z', '2026-11-23T05:00:00Z', 1, 'Battery first', 60),
]

// Plan.Blocks is the chart's version: the night charge as one block. It
// differs from tableBlocks so rendering the wrong list fails the test too.
const chartBlocks = [
  tableBlocks[0],
  { ...tableBlocks[1], End: tableBlocks[2].End },
  ...tableBlocks.slice(3),
]

type ChartDay = 'both'

const ranges: Record<ChartDay, Range> = {
  both: { Key: 'both', Label: 'Today + tomorrow', From: '2026-11-20T23:00:00Z', To: '2026-11-22T23:00:00Z' },
}

function chart(r: Range): PlanData {
  const from = Date.parse(r.From)
  const to = Date.parse(r.To)
  const point: PlanPoint = {
    t: from,
    end: from + 30 * 60_000,
    mode: 'Load first',
    modeClass: '',
    soc: 50,
    buy: 1,
    sell: 0.5,
    pv: 0,
    load: 0.5,
    import: 0.5,
    export: 0,
    cost: 0.5,
    forecast: false,
    source: 'plan',
  }
  return { start: from, end: to, now: from, points: [point], blocks: [], maxPrice: 1 }
}

// Only the settings the planner card reads; the full Settings type is the
// planner's configuration and irrelevant here.
const settings = { battery_kwh: 10, inverter_kw: 6 } as Settings

const plan: Plan = {
  Settings: settings,
  SOC: 50,
  SOCKnown: true,
  Start: tableBlocks[0].Start,
  End: tableBlocks[tableBlocks.length - 1].End,
  Hours: 64,
  Slots: null,
  Blocks: chartBlocks,
  TableBlocks: tableBlocks,
  ChargeRate: 0,
  StopCharge: 0,
  BFRate: 0,
  BFStop: 0,
  Cost: 0,
  Baseline: 0,
  Saving: 0,
  ImportKWh: 0,
  ExportKWh: 0,
  GridChargeKWh: 0,
  ForecastFrom: tableBlocks[3].Start,
  LoadDaysFound: 7,
  NoPV: false,
  Warnings: null,
  Override: null,
  OverrideActive: false,
}

// What /api/overview returns: the chart covers today and tomorrow (48 h) and
// TableBlocks is always the whole plan.
function overview(day: ChartDay): OverviewData {
  return {
    BatteryKWh: 10,
    GaugeMaxW: 6000,
    ChartRange: ranges[day],
    PlanChart: chart(ranges[day]),
    Plan: plan,
    TableBlocks: tableBlocks,
  } satisfies OverviewData
}

function json(body: unknown) {
  return Promise.resolve(new Response(JSON.stringify(body), { headers: { 'Content-Type': 'application/json' } }))
}

let overviewRequests: string[]

beforeEach(() => {
  overviewRequests = []
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://localhost')
      if (url.pathname === '/api/overview') {
        const day = url.searchParams.get('chart') ?? 'today'
        overviewRequests.push(day)
        if (day !== 'both') throw new Error(`no fixture for chart=${day}`)
        return json(overview('both'))
      }
      if (url.pathname === '/api/planner/review/status') return json({ status: 'none' })
      return json({})
    }),
  )
})

afterEach(() => {
  vi.unstubAllGlobals()
})

// The "From" cell of every row in the Charge planner list.
function plannerRows(): string[] {
  const card = screen.getByText('Charge planner').closest('[data-slot="card"]') as HTMLElement
  const body = within(card).getByRole('table').querySelector('tbody') as HTMLElement
  return within(body)
    .getAllByRole('row')
    .map((row) => within(row).getAllByRole('cell')[0].textContent ?? '')
}

const inRange = (b: Block, r: Range) =>
  Date.parse(b.Start) < Date.parse(r.To) && Date.parse(b.End) > Date.parse(r.From)

describe('Overview Charge planner list', () => {
  it('fixture spans more than one chart day', () => {
    // Guards the test itself: if every block fell inside the chart's window,
    // a list filtered to it would still pass.
    expect(tableBlocks.some((b) => !inRange(b, ranges.both))).toBe(true)
  })

  it('shows the whole plan in the two-day chart', async () => {
    const want = tableBlocks.map((b) => dayTime(b.Start))
    render(<Overview />)

    await waitFor(() => expect(screen.getByTestId('plan-chart').dataset.start).toBe(String(Date.parse(ranges.both.From))))
    expect(overviewRequests).toContain('both')
    expect(plannerRows()).toEqual(want)
  })
})
