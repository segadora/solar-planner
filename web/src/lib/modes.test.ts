import { describe, expect, it } from 'vitest'
import { blockLevel, blockRateText } from './modes'
import type { Block } from '@/types/api'

const block = (b: Partial<Block>): Block => ({
  Start: '2026-12-07T01:00:00+01:00', End: '2026-12-07T05:00:00+01:00',
  Mode: 1, Label: 'Battery first · charge from grid', Class: 'batfirst',
  GridKWh: 0, SOC0: 43, SOC1: 81, Rate: 50, ...b,
})

describe('plan rows', () => {
  it("show the car's power and level in a car block, not the held house battery's", () => {
    const car = block({ Label: 'Car charging', Class: 'car', SOC0: 81.2, SOC1: 81.2, Rate: 0,
      CarRate: 100, CarSOC0: 33, CarSOC1: 80, CarSOCKnown: true })
    expect(blockRateText(car)).toBe('100 %')
    expect(blockLevel(car)).toEqual({ text: '33 → 80 %', car: true })
  })

  it('show no car level for a plan made without one', () => {
    const car = block({ Class: 'car', CarRate: 40 })
    expect(blockRateText(car)).toBe('40 %')
    expect(blockLevel(car)).toEqual({ text: '–', car: true })
  })

  it("show the house battery's rate and level elsewhere", () => {
    expect(blockRateText(block({}))).toBe('50 %')
    expect(blockLevel(block({}))).toEqual({ text: '43 → 81 %', car: false })
    expect(blockRateText(block({ Mode: 0 }))).toBe('–')
  })
})
