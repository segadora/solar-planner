import { describe, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import { PlannerCard } from './PlannerCard'
import type { Block, Plan } from '@/types/api'

vi.mock('@/lib/app-state', () => ({ useAppState: () => ({ app: {}, refresh: () => {} }) }))
vi.mock('@/lib/api', () => ({ getJSON: () => new Promise(() => {}), postForm: vi.fn() }))

const battery = {
  Start: '2026-12-11T00:00:00Z', End: '2026-12-11T03:00:00Z', Mode: 1, Label: 'Battery first · charge from grid',
  Class: 'batfirst', GridKWh: 20, SOC0: 20, SOC1: 80, Rate: 40,
} as Block

const car = {
  Start: '2026-12-11T01:00:00Z', End: '2026-12-11T03:00:00Z', Mode: 0, Label: 'Car charging', Class: 'car',
  GridKWh: 22, SOC0: 0, SOC1: 0, Rate: 0, CarRate: 100, CarSOC0: 47, CarSOC1: 80, CarSOCKnown: true,
} as Block

const plan = (cars: Block[]) => ({
  Settings: { battery_kwh: 25, inverter_kw: 10 }, SOC: 20, SOCKnown: true, Slots: [], CarBlocks: cars,
  Cost: 0, Saving: 0, ImportKWh: 0, ExportKWh: 0,
}) as unknown as Plan

describe('PlannerCard', () => {
  it('shows the battery plan and the car plan as two tables', () => {
    render(<PlannerCard plan={plan([car])} blocks={[battery]} />)
    expect(screen.getAllByRole('table')).toHaveLength(2)
    const cars = screen.getByRole('table', { name: 'Car plan' })
    expect(within(cars).getByText('47 → 80 %')).toBeTruthy()
    expect(within(cars).getByText('100 %')).toBeTruthy()
    expect(within(cars).getByText('22.0 kWh')).toBeTruthy()
    expect(within(cars).queryByText('40 %')).toBeNull()
  })

  it('has no car plan without a car session', () => {
    render(<PlannerCard plan={plan([])} blocks={[battery]} />)
    expect(screen.queryByRole('table', { name: 'Car plan' })).toBeNull()
  })
})
