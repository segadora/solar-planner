import { fixed } from '@/lib/format'
import type { Block } from '@/types/api'

// planner.Mode int → English name (Mode.String() equivalent). The i18n table
// translates these to Danish.
export function modeName(mode: number): string {
  switch (mode) {
    case 1:
      return 'Battery first'
    case 2:
      return 'Grid first'
    default:
      return 'Load first'
  }
}

// String mode name (e.g. "battery_first") → CSS tag class and English label.
export function modeClassFromName(name: string): string {
  switch (name) {
    case 'battery_first':
    case 'charge':
      return 'batfirst'
    case 'hold':
      return 'hold'
    case 'grid_first':
      return 'gridfirst'
    default:
      return 'loadfirst'
  }
}

export function modeLabelFromName(name: string): string {
  switch (name) {
    case 'battery_first':
      return 'Battery first'
    case 'grid_first':
      return 'Grid first'
    case 'charge':
      return 'Charge'
    case 'hold':
      return 'Hold battery'
    default:
      return 'Load first'
  }
}

// An AI suggestion is only a mode plus charge_rate/stop_charge, so Battery
// first has to be split the same way the plan table splits it: charging from
// the grid is not the same as holding the level. The split is exact only with
// the state of charge the block starts from, because a stop level at or below
// the battery's current level just holds; pass `soc` when the caller knows it.
// Without it the label stays plain "Battery first" instead of guessing.
type AIBlock = { mode: string; charge_rate?: number; stop_charge?: number }

// The `<= 0` guard is defensive: ValidateAISuggestion fills a missing rate or
// stop with the configured Battery first limits, so a stored suggestion always
// has both above zero and holds only via the stop level.
export function aiChargesFromGrid(b: AIBlock, soc?: number): boolean | undefined {
  if (b.mode !== 'battery_first') return false
  if ((b.charge_rate ?? 0) <= 0 || (b.stop_charge ?? 0) <= 0) return false
  if (soc === undefined) return undefined
  return (b.stop_charge ?? 0) > soc + 0.5
}

export function aiModeClass(b: AIBlock, soc?: number): string {
  if (b.mode !== 'battery_first') return modeClassFromName(b.mode)
  return aiChargesFromGrid(b, soc) === false ? 'hold' : 'batfirst'
}

export function aiModeLabel(b: AIBlock, soc?: number): string {
  if (b.mode !== 'battery_first') return modeLabelFromName(b.mode)
  switch (aiChargesFromGrid(b, soc)) {
    case true:
      return 'Battery first · charge from grid'
    case false:
      return 'Battery first · hold battery'
    default:
      return 'Battery first'
  }
}

/** The rate column of a plan row: the car's charging power (as a share of
 *  its maximum) in a car block, else the Battery first charge rate. */
export function blockRateText(b: Block): string {
  if (b.Class === 'car') return b.CarRate ? `${fixed(b.CarRate, 0)} %` : '–'
  return b.Mode === 1 ? `${fixed(b.Rate, 0)} %` : '–'
}

/** The level column of a plan row: the car's level in a car block (the
 *  house battery only holds there), else the house battery's. car is true
 *  when the range is the car's. */
export function blockLevel(b: Block): { text: string; car: boolean } {
  if (b.Class === 'car') {
    if (!b.CarSOCKnown || b.CarSOC0 === undefined || b.CarSOC1 === undefined) return { text: '–', car: true }
    return { text: `${fixed(b.CarSOC0, 0)} → ${fixed(b.CarSOC1, 0)} %`, car: true }
  }
  return { text: `${fixed(b.SOC0, 0)} → ${fixed(b.SOC1, 0)} %`, car: false }
}
