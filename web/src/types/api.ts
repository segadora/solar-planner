// Shapes returned by the Go JSON API. Page-data keys are the Go struct field
// names (PascalCase, no json tags); chart payloads keep their camelCase tags
// (see ../types.ts).

import type { PlanData, PricesData, SolarData } from '../types'

export interface Settings {
  battery_kwh: number
  inverter_kw: number
  max_charge_rate: number
  max_stop_charge: number
  min_soc: number
  round_trip_eff: number
  sell_fee: number
  grid_first_enabled: boolean
  load_days: number
  default_load_kw: number
  full_charge: boolean
  /** local time of day ("HH:MM") the daily full charge starts */
  full_charge_from: string
  /** Solcast estimate the plan uses: 'p10' | 'p50' | 'p90' ('' = p50) */
  pv_forecast?: string
  car_capacity_kwh: number
  car_max_kw: number
  /** local time of day ("HH:MM") the car must be at its charge limit by; '' = none */
  car_ready_by?: string
  car_battery?: string
  /** what charging with surplus may buy from the grid, W */
  car_surplus_grid_w?: number
  auto_control: boolean
  /** how the inverter takes its periods: 'classic' | 'time_period' ('' = classic) */
  inverter_firmware?: string
  control_slot: number
  soc_drift_pct: number
  guard_enabled: boolean
  guard_metric: string
  guard_limit_w: number
  guard_release_w: number
  guard_trip_delay_s: number
  guard_release_delay_s: number
  guard_action: string
  guard_fail_safe: boolean
  guard_max_amps: number
  guard_voltage: number
  guard_phases: number
  guard_cooldown_s: number
  guard_charge_factor: number
  guard_margin_w: number
}

export interface Override {
  kind: string
  mode: string
  until: string
  blocks?: OverrideBlock[]
  created_at: string
}

export interface OverrideBlock {
  start: string
  end: string
  mode: string
  charge_rate: number
  stop_charge: number
  reason: string
}

export interface Credentials {
  solcast_api_key: string
  solcast_resource_id: string
  carnot_api_key: string
  carnot_user: string
  carnot_hours: number
  grid_operator: string
  price_area: string
  ai_provider: string
  ai_api_key: string
  ai_model: string
  ai_base_url: string
  growatt_host: string
  growatt_unit: number
  mercedes_access_token: string
  mercedes_refresh_token: string
  mercedes_vin: string
  mercedes_region: string
  mqtt_broker?: string
  mqtt_user?: string
  mqtt_password?: string
  mqtt_prefix?: string
  mqtt_discovery?: boolean
  mqtt_discovery_prefix?: string
  mqtt_inverter_writes?: boolean
}

// The MQTT bridge's connection (GET /api/settings → MQTT).
export interface MQTTStatus {
  state: 'off' | 'connecting' | 'connected' | 'error'
  error?: string
  since: string
  broker?: string
  configured: boolean
  prefix: string
  last_command?: string
}

export interface Charger {
  id: string
  name: string
  deviceId: string
  operatingMode: number
  isOnline: boolean
  /** live charging power in watts, when the charger's state carries it */
  powerW?: number
  /** the charger's FinalStopActive observation: a pause is in effect */
  paused?: boolean
  /** set for a charger whose speed can be limited, in amps per phase */
  speed?: ChargerSpeed
}

export interface ChargerSpeed {
  minA: number
  maxA: number
  /** the limit in effect; missing when it is not known */
  limitA?: number
}

/** State of one switchable integration (GET /api/integrations). */
export interface IntegrationState {
  Name: string
  Title: string
  Disabled: boolean
  /** disabled by the failure threshold rather than by the user */
  Auto: boolean
  Failures: number
  NextAttempt: string | null
  LastError: string
  LastFailure: number
  DisabledAt: number
}

/** a car with its own charger */
export interface CarView {
  ID: number
  Name: string
  ChargerID: string
  ChargerName: string
  /** 0 while the charger is not reporting */
  OperatingMode: number
  SOC: number | null
  ReadyBy: string
  TargetSOC: number
}

export interface SurplusStatus {
  State: 'unplugged' | 'waiting' | 'charging' | 'manual' | 'stopped' | 'finished' | 'no_readings' | 'speed_failed' | 'no_charger' | 'no_speed' | 'read_only'
  /** the charger it is about; empty without one */
  ChargerID: string
  /** the surplus averaged over five minutes, W */
  AvgW: number
  /** the surplus a charge takes, what may be bought taken off, W */
  NeedW: number
  /** the charge speed while charging, A per phase */
  Amps: number
}

export interface CarStatus {
  /** the cars with their own charger; null with a single car */
  Cars?: CarView[] | null
  Configured: boolean
  Active: boolean
  Since: string
  Chargers: Charger[] | null
  LastAt: string
  Err: string
  /** always false; kept for the iOS app */
  Disabled?: boolean
  /** the default car's own battery, as its bridge reports it */
  Mercedes?: MercedesStatus
  /** a charge the app started (a plan slot or the start button) */
  Started?: boolean
  /** a session the start button asked for */
  Manual?: boolean
  /** the stop button holds the plan off until its charging window ends */
  Stopped?: boolean
  /** the current half hour's planned car charging power, kW */
  PlanKW?: number
  /** the state of charge planned car charging charges to (0 = off) */
  TargetSOC?: number
  /** the time of day ("HH:MM") planned car charging is done by; empty: no deadline */
  ReadyBy?: string
  /** the Overview card's charging mode: "now" authorizes charging as soon as the car is plugged in, whatever the plan says; "later" leaves it to the plan's cheapest hours; "surplus" charges only from solar power that would be exported */
  Mode?: string
  /** what the surplus mode is doing; absent in the other modes, and until its first check */
  Surplus?: SurplusStatus | null
}

export interface Car {
  id: number
  name: string
  capacity_kwh: number
  max_kw: number
  ready_by: string
  default: boolean
  soc: number | null
  seen_at: string | null
  /** the car's own charger, '' = none */
  charger_id?: string
}

/** The default car's state (the name predates the cars list). */
export interface MercedesStatus {
  Configured: boolean
  Name?: string
  SeenAt?: string
  /** state of charge in %, when a poll has succeeded */
  SOC?: number | null
  /** when the car measured SOC (can be hours old for a parked car) */
  SOCAt?: string
  VIN?: string
  Err?: string
  /** the Mercedes integration is switched off; the SOC is unknown */
  Disabled?: boolean
}

export interface GuardStatus {
  Enabled: boolean
  Tripped: boolean
  Applied: boolean
  Metric: string
  LimitW: number
  ReleaseW: number
  LastValueW: number
  LastAt: string
  MaxAmps: number
  Voltage: number
  Phases: number
  MaxAllowedW: number
  Action: string
}

export interface Suggestion {
  summary: string
  risks: string[] | null
  overrides: AIOverride[] | null
  expected_cost_kr: number
}

export interface AIOverride {
  start: string
  end: string
  mode: string
  charge_rate: number
  stop_charge: number
  reason: string
  // Simulated by the server for the period; absent from what the model returns.
  soc_start?: number
  soc_end?: number
  grid_kwh?: number
}

export interface AIReview {
  ID: number
  CreatedAt: string
  Status: string
  Provider: string
  Model: string
  Summary: string
  Suggestion: Suggestion | null
  Error: string
  AppliedAt: string
}

export interface AppState {
  Now: string
  PlannerEnabled: boolean
  SlotNumbers: number[]
  AIConfigured: boolean
  HealthState?: string
  Version?: string
  /** the inverter's work mode ("Load first" …); absent when the inverter is unreadable */
  DeviceMode?: string
  Guard: GuardStatus
  Car: CarStatus
  LastEvent?: Event | null
  AIConfig?: { Provider: string; Model: string; BaseURL: string }
  AIReview?: AIReview | null
  Control?: Settings
  Override?: Override
  OverrideLabel?: string
  OverrideActive?: boolean
  AIOverrideActive?: boolean
}

export interface Event {
  ID: number
  At: string
  Kind: string
  Source: string
  Action: string
  Detail: string
  Result: string
  Error: string
}

export interface Slot {
  Start: string
  End: string
  Hours: number
  Buy: number
  Sell: number
  PV: number
  Load: number
  Forecast: boolean
  Mode: number
  Charging: boolean
  SOC0: number
  SOC1: number
  Step: { Import: number; Export: number; Charge: number; Discharge: number; E1: number; Cost: number }
  ModeClass: string
  /** the class of what the battery does, also while the car charges */
  BatteryClass: string
  CarKW: number
  Source: string
  Current: boolean
  Rate: number
}

export interface Block {
  Start: string
  End: string
  Mode: number
  Label: string
  Class: string
  GridKWh: number
  SOC0: number
  SOC1: number
  Rate: number
  /** car charging blocks (Class 'car'): the car's charging speed in percent
   *  and the car's level */
  CarRate?: number
  CarSOC0?: number
  CarSOC1?: number
  CarSOCKnown?: boolean
  /** with several cars, whose session it is */
  CarID?: number
  CarName?: string
}

export interface Plan {
  Settings: Settings
  SOC: number
  SOCKnown: boolean
  Start: string
  End: string
  Hours: number
  /** when the plan was made (the stored plan document's creation) */
  CreatedAt?: string
  Slots: Slot[] | null
  Blocks: Block[] | null
  /** the battery plan */
  TableBlocks: Block[] | null
  /** the car plan: its charging sessions */
  CarBlocks?: Block[] | null
  ChargeRate: number
  StopCharge: number
  BFRate: number
  BFStop: number
  Cost: number
  Baseline: number
  Saving: number
  ImportKWh: number
  ExportKWh: number
  GridChargeKWh: number
  ForecastFrom: string
  LoadDaysFound: number
  NoPV: boolean
  Warnings: string[] | null
  Override: Override | null
  OverrideActive: boolean
}

export interface InverterStatus {
  SiteName: string
  DeviceMode: string
  SOC: string
  BatteryPower: string
  PVPower: string
  GridPower: string
  LoadPower: string
  GridVoltage: string
  BatteryPowerW: number
  PVPowerW: number
  GridPowerW: number
  LoadPowerW: number
  SOCPercent: number
  SOCKnown: boolean
  BFChargeRate: string
  BFStopCharge: string
  /** every value the status read saw, by topic (no units) */
  Values?: Record<string, string>
}

export interface Range {
  Key: string
  Label: string
  From: string
  To: string
}

export interface OverviewData {
  Status?: InverterStatus
  StatusError?: string
  BatteryKWh: number
  GaugeMaxW: number
  BatteryRate?: number
  SolarTodayKWh?: number
  SolarPeakW?: number
  PriceOre?: number
  Plan?: Plan
  PlanRun?: JobHealth | null
  /** every covered integration; the page alerts on the auto-disabled ones */
  Integrations?: IntegrationState[]
  ChartRange?: Range
  PlanChart?: PlanData
  /** the whole plan's blocks; the planner list never follows the chart's day */
  TableBlocks?: Block[] | null
  PlannerError?: string
}

export interface PlanPageData {
  Plan?: Plan
  SlotsRange?: Range
  Slots?: Slot[] | null
  PlannerError?: string
}

export interface PriceNow {
  Start: string
  End: string
  Spot: number
  Grid: number
  FeedIn: number
  System: number
  Markup: number
  VAT: number
  Total: number
  Complete: boolean
  NoGrid: boolean
  Forecast: boolean
}

export interface DayStats {
  Label: string
  Forecast: boolean
  Min: number
  Max: number
  Avg: number
  MinAt: string
  MaxAt: string
  CheapestHour: string
  CheapestHourAvg: number
}

export interface PricesSummary {
  Area: string
  GridName: string
  Now: PriceNow | null
  Days: DayStats[] | null
  TomorrowMissing: boolean
  Incomplete: boolean
  GridMissing: boolean
  SpotUpdated: string
  TariffUpdated: string
  ForecastUpdated: string
  ForecastFrom: string
  LastError: string
  HasData: boolean
}

export interface PricesPageData {
  Prices?: PricesSummary | null
  PricesChart?: PricesData
  PricesError?: string
}

export interface DayRow {
  Label: string
  IsToday: boolean
  IsFuture: boolean
  HasForecast: boolean
  KWh: number
  KWh10: number
  KWh90: number
  HasActual: boolean
  ActualKWh: number
  HasCompare: boolean
  CompareFc: number
  CompareAc: number
  DiffPct: number
}

export interface ForecastSummary {
  SiteName: string
  Capacity: number
  Today: DayRow
  Remaining: number
  NowKW: number
  Days: DayRow[] | null
  NotConfigured: boolean
  LastUpdated: string
  LastError: string
  HasData: boolean
  HasActuals: boolean
}

export interface SolarPageData {
  Forecast?: ForecastSummary | null
  SolarChart?: SolarData
  ForecastError?: string
}

export interface Totals {
  Periods: number
  LoadKWh: number
  PVKWh: number
  ImportKWh: number
  ExportKWh: number
  BattKWh: number
  /** measured battery flows (total/battery_power): charged into / delivered by the battery */
  BattInKWh?: number
  BattOutKWh?: number
  CostNoSolar: number
  CostSolarOnly: number
  CostActual: number
  MissingPrice: number
}

export interface SavingsDay extends Totals {
  Date: string
  Rolling7: number
}

export interface SavingsReport {
  From: string
  To: string
  All: Totals
  Today: Totals
  Last7: Totals
  Month: Totals
  Days: SavingsDay[] | null
}

export interface SavingsPageData {
  Savings?: SavingsReport | null
  SavingsError?: string
}

export interface JobRun {
  Job: string
  Source: string
  Started: string
  Finished: string
  Status: string
  Message: string
}

export interface JobHealth {
  Name: string
  Title: string
  Schedule: string
  Every: number
  Last: JobRun
  HasRun: boolean
  LastOK: string
  LastFailure: JobRun
  Failures24h: number
  Runs24h: number
  Late: boolean
  /** false = stopped by the user; its scheduled runs are skipped until started */
  Enabled: boolean
}

export interface HealthPageData {
  Health?: JobHealth[]
  HealthError?: string
  /** the integration behind each fetch job, keyed by job name */
  Integrations?: Record<string, IntegrationState>
}

export interface LogPageData {
  NextRun: string
  Events?: Event[] | null
  LogError?: string
  Plan?: Plan
  Expected?: Block[] | null
}

export interface SettingsPageData {
  PlannerEnabled: boolean
  Conn?: Credentials
  ConnError?: string
  PlannerSettings?: Settings
  GuardMaxW?: number
  PlanRun?: JobHealth | null
  Control?: Settings
  Car: CarStatus
  MQTT?: MQTTStatus
  SlotNumbers: number[]
  PlanError?: string
  GridOperators?: GridOperator[]
  DefaultGridOperator?: string
  PriceAreas?: string[]
  DefaultPriceArea?: string
}

// prices.GridOperator: a grid company (netselskab) whose tariff is added.
export interface GridOperator {
  name: string
  company: string
  gln: string
  charge_codes: string[]
}

// Helper: compute savings from totals (ports savings.Totals methods).
export function saved(t: Totals): number {
  return t.CostNoSolar - t.CostActual
}
export function solarSaved(t: Totals): number {
  return t.CostNoSolar - t.CostSolarOnly
}
export function batterySaved(t: Totals): number {
  return t.CostSolarOnly - t.CostActual
}
export function hours(t: Totals): number {
  return t.Periods * 0.5
}

/** One bucket of a topic's stored history: the coverage-weighted mean of its
 *  minute roll-ups over the bucket that starts at t. */
export interface InverterPoint {
  t: number // unix ms, bucket start
  v: number
}

/** One topic's stored history as GET /api/inverter returns it. */
export interface InverterSeries {
  unit: string
  points: InverterPoint[]
}

/** GET /api/inverter: the recorder's stored history of the inverter page's
 *  topics. A topic the inverter does not publish (or the recorder has not stored)
 *  is absent or has no points; the card shows "No data" for it. */
export interface InverterHistoryData {
  from: string
  to: string
  hours: number
  series: Record<string, InverterSeries>
}

/** How an inverter setting's registers are decoded and edited
 *  (internal/growatt/settings.go). */
export type InverterSettingKind = 'number' | 'enum' | 'bool' | 'temp' | 'text' | 'bits' | 'clock'

export interface InverterOption {
  value: number
  label: string
}

/** One setting of GET /api/inverter/settings, with its current value. */
export interface InverterSetting {
  id: string
  group: string
  label: string
  reg: number
  count: number
  kind: InverterSettingKind
  /** number: value = raw × scale */
  scale?: number
  signed?: boolean
  unit?: string
  min: number
  max: number
  /** raw values outside min–max with a meaning (e.g. 255: not limited) */
  special?: InverterOption[]
  options?: InverterOption[]
  readOnly?: boolean
  /** confirm before writing: it can stop the inverter, the battery or the grid connection */
  danger?: boolean
  /** written by automatic control */
  managed?: boolean
  note?: string
  /** decoded: a number in the unit, an enum/bool's raw number, text, "2006-01-02T15:04:05", hex bits */
  value: string
  raw: number[] | null
  error?: string
}

export interface InverterSettingsGroup {
  id: string
  title: string
  settings: InverterSetting[]
}

/** One time-of-use period (work mode slot). */
export interface InverterTouPeriod {
  n: number
  enabled: boolean
  priority: string
  start: string
  end: string
  raw: [number, number]
  /** time-period firmware: the weekdays it runs on ('Mon' … 'Sun'); absent = every day */
  days?: string[]
}

/** GET /api/inverter/settings. */
export interface InverterSettingsData {
  groups: InverterSettingsGroup[]
  tou: InverterTouPeriod[] | null
  touError?: string
  /** the firmware chosen under Automatic control: 'classic' | 'time_period' */
  firmware?: string
  /** the priorities a period can be written with on it */
  priorities?: string[]
  /** register blocks the inverter didn't answer */
  errors?: string[]
  /** CONTROL_ENABLED=false: every write is refused */
  readOnly: boolean
  /** the planner owns time-of-use periods 1–plannerSlots (1: slot 1 runs the plan); the rest are the user's */
  plannerSlots: number
  /** the planner owns the managed settings and its periods now */
  managed: boolean
  guardTripped: boolean
}

export interface InverterRegister {
  reg: number
  value: number
  name?: string
}

export interface InverterRegisterBlock {
  space: 'holding' | 'input'
  start: number
  count: number
  registers: InverterRegister[]
  error?: string
}

/** GET /api/inverter/registers. */
export interface InverterRegistersData {
  blocks: InverterRegisterBlock[]
}

/** GET /api/recorder (and the reply of POST /api/recorder/settings). */
export interface RecorderStatus {
  /** false until the recorder has written its state or a metric */
  available: boolean
  state: {
    source: string
    connected: boolean
    /** running: readings arrive; waiting: the inverter is not set up yet;
     *  stalled: connected but silent for 2 min; error: see last_error */
    phase: 'running' | 'waiting' | 'stalled' | 'error'
    /** zero time before the first reading */
    last_reading: string
    last_error: string
    started_at: string
  } | null
  metric_count: number
  db_bytes: number
  wal_bytes: number
  samples?: { from: string; to: string }
  archive?: { from: string; to: string }
  minutes?: { from: string; to: string }
  /** when the recorder last measured the spans and estimates; null = not yet */
  stats_at: string | null
  /** estimated (not measured) tier sizes in bytes; null = not measured yet */
  estimated_bytes: { samples: number; minutes: number; archive: number; raw_blocks: number } | null
  retention: { recent_days: number; archive_days: number; minute_days: number }
  now: string
  /** estimated bytes a year the tiers kept forever add, from the last 24 h; 0 when none,
   *  null when the recorder has not measured yet */
  growth_per_year_bytes: number | null
  /** one of a fixed set of server sentences about the recording (e.g. why it could not be read); the card translates it with t() and the page still works */
  note?: string
  /** the saved settings are unusable and the defaults are shown */
  settings_error?: string
}
