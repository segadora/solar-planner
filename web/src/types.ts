export interface PlanPoint {
  t: number
  end: number
  mode: string
  modeClass: string
  soc?: number       // planned SOC; absent for periods before the plan starts
  actualSoc?: number // measured SOC, undefined when no measurement
  buy: number
  sell: number
  pv: number
  load: number
  import: number
  export: number
  cost: number
  forecast: boolean
  source: string
}

export interface PlanBlock {
  t: number
  end: number
  mode: string
  label: string
  class: string
  soc0: number
  soc1: number
  gridKwh: number
}

export interface PlanData {
  start: number
  end: number
  now: number
  forecastFrom?: number
  points: PlanPoint[]
  blocks: PlanBlock[]
  carBlocks?: PlanBlock[] | null
  maxPrice: number
}

export interface PricePoint {
  t: number
  end: number
  total: number
  spot: number
  grid: number
  system: number
  markup: number
  vat: number
  tier: string
  forecast: boolean
}

export interface PricesData {
  now: number
  forecastFrom?: number
  points: PricePoint[]
  minY: number
  maxY: number
}

export interface SolarPoint {
  t: number
  end: number
  p50: number
  p10: number
  p90: number
  actual: number
  hasActual: boolean
  hasForecast: boolean
}

export interface SolarData {
  now: number
  points: SolarPoint[]
}

export type ChartType = 'plan' | 'prices' | 'solar'
