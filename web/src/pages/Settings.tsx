import { useEffect, useState } from 'react'
import { usePage } from '@/lib/use-page'
import { SettingsSkeleton } from '@/components/skeletons'
import { useI18n } from '@/lib/i18n'
import { useAppState } from '@/lib/app-state'
import { ago, fixed, isZeroTime } from '@/lib/format'
import { postForm } from '@/lib/api'
import { reloadAll } from '@/lib/use-page'
import { Button } from '@/components/ui/button'
import { Card, CardAction, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Badge } from '@/components/ui/badge'
import { Tabs, TabsList, TabsTrigger, TabsContent } from '@/components/ui/tabs'
import { ErrorNote, Muted } from '@/components/common'
import {
  SettingsForm,
  NumberField,
  TextField,
  SecretField,
  SelectField,
  CheckField,
} from '@/components/settings/form'
import { CarsCard } from '@/components/settings/CarsCard'
import { RecordingCard } from '@/components/settings/RecordingCard'
import { IntegrationSwitch, IntegrationStatus } from '@/components/IntegrationSwitch'
import type { Settings as S, SettingsPageData, Charger, Credentials, IntegrationState, MQTTStatus, CarStatus, CarView, SurplusStatus } from '@/types/api'

function ConfiguredBadge({ on }: { on: boolean }) {
  const { t } = useI18n()
  return on ? (
    <Badge variant="secondary">{t('Configured')}</Badge>
  ) : (
    <Badge variant="outline">{t('Not configured')}</Badge>
  )
}

function PlannerSettings({ ps, locked }: { ps: S; locked: boolean }) {
  const { t } = useI18n()
  return (
    <Card id="planner">
      <CardHeader>
        <CardTitle>{t('Charge planner')}</CardTitle>
      </CardHeader>
      <CardContent>
        <SettingsForm path="/planner/settings" submit={t('Save settings')} disabled={locked}
          values={{
            round_trip_eff: ps.round_trip_eff, sell_fee: ps.sell_fee,
            load_days: ps.load_days,
            default_load_kw: ps.default_load_kw, soc_drift_pct: ps.soc_drift_pct,
            full_charge: ps.full_charge, full_charge_from: ps.full_charge_from,
            pv_forecast: ps.pv_forecast || 'p50',
          }}
          note={locked ? <Muted>🔒 {t('Control is locked.')}</Muted> : undefined}>
          <NumberField name="round_trip_eff" label="Round-trip efficiency" unit="%" step="1" />
          <NumberField name="sell_fee" label="Sell fee" unit="kr/kWh off spot" step="0.01" />
          <NumberField name="load_days" label="Consumption history" unit="days" step="1" />
          <NumberField name="default_load_kw" label="Load without history" unit="kW" step="0.1" />
          <NumberField name="soc_drift_pct" label="Replan when the battery is more than" unit="%" step="1" min="1" max="100" />
          <SelectField name="pv_forecast" label="Solar forecast for the plan" options={[
            { value: 'p50', label: t('P50 (expected)') },
            { value: 'p10', label: t('P10 (pessimistic)') },
            { value: 'p90', label: t('P90 (optimistic)') },
          ]} />
          <CheckField name="full_charge" label="Daily full charge" />
          <TextField name="full_charge_from" label="Full charge starts at" type="time" />
        </SettingsForm>
      </CardContent>
    </Card>
  )
}

// InverterCard is the inverter side of the planner settings: the battery and
// power limits and the Grid first mode settings. Saved independently of the
// planner's own fields (see planner.FromForm).
function InverterCard({ ps, locked }: { ps: S; locked: boolean }) {
  const { t } = useI18n()
  return (
    <Card id="inverter">
      <CardHeader>
        <CardTitle>{t('Inverter')}</CardTitle>
      </CardHeader>
      <CardContent>
        <SettingsForm path="/planner/settings" submit={t('Save inverter')} disabled={locked}
          values={{
            battery_kwh: ps.battery_kwh, inverter_kw: ps.inverter_kw, max_charge_rate: ps.max_charge_rate,
            max_stop_charge: ps.max_stop_charge, min_soc: ps.min_soc, grid_first_enabled: ps.grid_first_enabled,
          }}
          note={locked ? <Muted>🔒 {t('Control is locked.')}</Muted> : undefined}>
          <NumberField name="battery_kwh" label="Battery capacity" unit="kWh" step="0.1" />
          <NumberField name="inverter_kw" label="Inverter power" unit="kW" step="0.1" />
          <NumberField name="max_charge_rate" label="Max charge power" unit="%" step="1" min="10" max="100" />
          <NumberField name="max_stop_charge" label="Max stop charge" unit="%" step="1" min="10" max="100" />
          <NumberField name="min_soc" label="Min battery, Load first" unit="%" step="1" />
          <CheckField name="grid_first_enabled" label="Allow Grid first" />
        </SettingsForm>
      </CardContent>
    </Card>
  )
}

// GuardCard is the overcurrent guard's settings, saved independently of the
// planner's (each card posts only its own fields; see planner.FromForm).
function GuardCard({ ps, locked }: { ps: S; locked: boolean }) {
  const { t } = useI18n()
  return (
    <Card id="guard">
      <CardHeader>
        <CardTitle>{t('Overcurrent guard')}</CardTitle>
      </CardHeader>
      <CardContent>
        <SettingsForm path="/planner/settings" submit={t('Save guard')} disabled={locked}
          values={{
            guard_enabled: ps.guard_enabled, guard_metric: ps.guard_metric, guard_limit_w: ps.guard_limit_w,
            guard_release_w: ps.guard_release_w, guard_trip_delay_s: ps.guard_trip_delay_s,
            guard_release_delay_s: ps.guard_release_delay_s, guard_action: ps.guard_action,
            guard_fail_safe: ps.guard_fail_safe, guard_max_amps: ps.guard_max_amps, guard_voltage: ps.guard_voltage,
            guard_phases: String(ps.guard_phases), guard_cooldown_s: ps.guard_cooldown_s,
            guard_charge_factor: ps.guard_charge_factor, guard_margin_w: ps.guard_margin_w,
          }}
          note={locked ? <Muted>🔒 {t('Control is locked.')}</Muted> : undefined}>
          <CheckField name="guard_enabled" label="Enable guard" />
          <SelectField name="guard_metric" label="Metric" options={[
            { value: 'grid', label: t('grid import') },
            { value: 'load', label: t('house load') },
          ]} />
          <NumberField name="guard_limit_w" label="Trip above" unit="W" step="10" />
          <NumberField name="guard_release_w" label="Release below" unit="W" step="10" />
          <NumberField name="guard_trip_delay_s" label="Trip delay" unit="s" step="1" />
          <NumberField name="guard_release_delay_s" label="Release delay" unit="s" step="1" />
          <SelectField name="guard_action" label="Action" options={[
            { value: 'load_first', label: t('Load first (stop charging)') },
            { value: 'hold', label: t('Hold battery') },
            { value: 'off', label: t('Turn slot off') },
          ]} />
          <CheckField name="guard_fail_safe" label="Fail-safe on stale data" />
          <NumberField name="guard_max_amps" label="Fuse" unit="A" step="1" />
          <NumberField name="guard_voltage" label="Voltage" unit="V" step="1" />
          <SelectField name="guard_phases" label="Phases" options={[
            { value: '1', label: '1 (L1)' },
            { value: '3', label: '3' },
          ]} />
          <NumberField name="guard_cooldown_s" label="Cooldown" unit="s" step="1" />
          <NumberField name="guard_charge_factor" label="Grid draw per kW of charge power" step="0.05" min="1" max="2" />
          <NumberField name="guard_margin_w" label="Charging headroom below the limit" unit="W" step="50" min="0" max="5000" />
        </SettingsForm>
      </CardContent>
    </Card>
  )
}

function Control({ ps, locked }: { ps: S; locked: boolean }) {
  const { t } = useI18n()
  return (
    <Card id="control">
      <CardHeader>
        <CardTitle>{t('Automatic control')}</CardTitle>
      </CardHeader>
      <CardContent>
        <SettingsForm path="/control" submit={t('Save automatic control')} disabled={locked}
          values={{ auto_control: ps.auto_control, inverter_firmware: ps.inverter_firmware || 'classic' }}>
          <CheckField name="auto_control" label="Enable automatic control" />
          <Muted className="sm:col-span-2">
            {t("When on, work mode slot 1 follows what the plan runs now (the other slots are left as you set them).")}
          </Muted>
          <SelectField name="inverter_firmware" label="Inverter firmware" full options={[
            { value: 'classic', label: t('Classic (Battery first / Grid first periods)') },
            { value: 'time_period', label: t('Time period (Growatt firmware from late 2026)') },
          ]} />
          <Muted className="sm:col-span-2">
            {t('Pick Time period if the Growatt app shows "Time period" slots: that firmware only applies a period written over Modbus once its extended register is written too.')}
          </Muted>
        </SettingsForm>
      </CardContent>
    </Card>
  )
}

function ServiceCard({
  id,
  title,
  configured,
  integration,
  children,
}: {
  id: string
  title: string
  configured: boolean
  integration?: IntegrationState
  children: React.ReactNode
}) {
  return (
    <Card id={id}>
      <CardHeader>
        <CardTitle>{title}</CardTitle>
        <CardAction className="flex items-center gap-3">
          <ConfiguredBadge on={configured} />
          <IntegrationSwitch state={integration} />
        </CardAction>
      </CardHeader>
      <CardContent>
        <IntegrationStatus state={integration} />
        {children}
      </CardContent>
    </Card>
  )
}

function InverterConnectionCard({ c }: { c: Credentials }) {
  const { t } = useI18n()
  return (
    <ServiceCard id="inverter-connection" title={t('Inverter')} configured={!!c.growatt_host}>
      <SettingsForm
        path="/connections/inverter"
        submit={t('Save connection')}
        successMsg="Saved and verified."
        values={{ growatt_host: c.growatt_host || '', growatt_unit: c.growatt_unit || 1 }}
      >
        <div className="space-y-3 sm:col-span-2">
          <div>
            <div className="font-medium">{t('Growatt (RS485 via serial server)')}</div>
            <Muted>
              {t('The serial server runs in Modbus TCP (gateway) mode on port 502 and forwards to the inverter\'s RS485 bus. Values, work mode slots and charge settings are read and written through it.')}
            </Muted>
          </div>
          <TextField name="growatt_host" label="Serial server address" placeholder="192.168.1.60:502" />
          <TextField name="growatt_unit" label="Modbus unit id" inputMode="numeric" />
        </div>
      </SettingsForm>
    </ServiceCard>
  )
}

const chargerModes: Record<number, string> = {
  1: 'No car',
  2: 'Waiting to charge',
  3: 'Charging',
  5: 'Connected, not charging',
}

/** With several cars: each one's state, and start or stop. Starting one
 * pauses the one that is charging. */
function CarControls({ cars }: { cars: CarView[] }) {
  const { t } = useI18n()
  const [err, setErr] = useState('')
  const send = async (action: 'start' | 'stop', charger: string) => {
    setErr('')
    try {
      await postForm(`/car/charge/${action}?charger=${encodeURIComponent(charger)}`, {})
      reloadAll()
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e))
    }
  }
  return (
    <div className="mb-3 space-y-2">
      {cars.map((c) => (
        <div key={c.ID} className="flex flex-wrap items-center justify-between gap-2 rounded-md border p-2 text-sm">
          <div>
            <span className="font-medium">{c.Name}</span>{' '}
            <Muted>
              {c.SOC != null ? `🔋 ${fixed(c.SOC, 0)} % · ` : ''}
              {t(chargerModes[c.OperatingMode] ?? 'unknown')}
              {c.ReadyBy ? ` · ${t('Ready by')} ${c.ReadyBy}` : ''}
            </Muted>
          </div>
          {c.OperatingMode === 3 ? (
            <Button size="sm" variant="outline" aria-label={`${t('Stop')} ${c.Name}`} onClick={() => send('stop', c.ChargerID)}>
              {t('Stop')}
            </Button>
          ) : c.OperatingMode === 2 || c.OperatingMode === 5 ? (
            <Button size="sm" variant="outline" aria-label={`${t('Start')} ${c.Name}`} onClick={() => send('start', c.ChargerID)}>
              {t('Start')}
            </Button>
          ) : null}
        </div>
      ))}
      <ErrorNote>{err}</ErrorNote>
    </div>
  )
}

/** One charger: its state, start and stop (unless its car has them above),
 * and the charge speed where the charger lets it be set (automatic: the
 * surplus sets it). */
function ChargerRow({ ch, buttons, automatic }: { ch: Charger; buttons: boolean; automatic: boolean }) {
  const { t } = useI18n()
  const { refresh } = useAppState()
  const [err, setErr] = useState('')
  const [busy, setBusy] = useState(false)
  const name = ch.name || ch.id
  const send = async (path: string, fields: Record<string, string>) => {
    setErr('')
    setBusy(true)
    try {
      await postForm(path, fields)
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e))
    } finally {
      setBusy(false)
      refresh()
      reloadAll()
    }
  }
  const speed = ch.speed
  const amps = speed ? Array.from({ length: speed.maxA - speed.minA + 1 }, (_, i) => speed.minA + i) : []
  return (
    <li className="space-y-1">
      <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1">
        <span>{name}</span>
        <Muted>
          {t(chargerModes[ch.operatingMode] ?? 'unknown')}
          {ch.isOnline ? '' : ` · ${t('offline')}`}
        </Muted>
      </div>
      {speed || buttons ? (
        <div className="flex flex-wrap items-center gap-2">
          {buttons && ch.operatingMode === 3 ? (
            <Button size="sm" variant="outline" disabled={busy} aria-label={`${t('Stop')} ${name}`}
              onClick={() => send('/car/charge/stop', { charger: ch.id })}>{t('Stop')}</Button>
          ) : buttons && (ch.operatingMode === 2 || ch.operatingMode === 5) ? (
            <Button size="sm" variant="outline" disabled={busy} aria-label={`${t('Start')} ${name}`}
              onClick={() => send('/car/charge/start', { charger: ch.id })}>{t('Start')}</Button>
          ) : null}
          {speed ? (
            <label className="flex items-center gap-2">
              {t('Charge speed')}
              <select value={speed.limitA ?? ''} disabled={busy || automatic} aria-label={`${t('Charge speed')} ${name}`}
                onChange={(e) => send('/car/limit', { charger: ch.id, amps: e.target.value })}
                className="h-9 rounded-md border bg-transparent px-2 text-sm">
                {speed.limitA ? null : <option value="" disabled>{t('unknown')}</option>}
                {amps.map((a) => <option key={a} value={a}>{a} A</option>)}
              </select>
            </label>
          ) : null}
        </div>
      ) : null}
      <ErrorNote>{err}</ErrorNote>
    </li>
  )
}

/** What the surplus mode is doing, in one line. */
function surplusText(s: SurplusStatus | null | undefined, t: (k: string) => string): string {
  const kw = (w: number) => `${fixed(w / 1000, 1)} kW`
  switch (s?.State) {
    case 'charging':
      return `${t('Charging with surplus')}${s.Amps ? ` · ${s.Amps} A` : ''} · ${t('surplus over 5 min')}: ${kw(s.AvgW)}`
    case 'manual':
      return t('Charging until you stop it, also without surplus.')
    case 'stopped':
      return t('Stopped by you until the car is unplugged or the mode is chosen again.')
    case 'finished':
      return t('The car has stopped charging by itself.')
    case 'no_readings':
      return t('No readings from the inverter, so the surplus is unknown.')
    case 'speed_failed':
      return t("The charger doesn't follow the charge speed. Tried again after 30 minutes.")
    case 'no_charger':
      return t("The charger doesn't report its state. A surplus charge is paused after 5 minutes.")
    case 'unplugged':
      return t('No car')
    case 'waiting':
      return `${t('Waiting for sun')} · ${t('surplus over 5 min')}: ${kw(s.AvgW)}, ${t('needs')} ${kw(s.NeedW)}`
  }
  return t('Checking the surplus…')
}

/** The charging mode, for chargers whose speed can follow the surplus. Without
 * a car in the plan, "later" is just charging by hand. */
function ChargingMode({ car, locked }: { car: CarStatus; locked: boolean }) {
  const { t } = useI18n()
  const { refresh } = useAppState()
  const [err, setErr] = useState('')
  const [busy, setBusy] = useState(false)
  const mode = car.Mode ?? 'later'
  const planned = (car.TargetSOC ?? 0) > 0
  const gridW = car.SurplusGridW ?? 0
  const gridSteps = [...new Set([...Array.from({ length: 16 }, (_, i) => i * 200), gridW])].sort((a, b) => a - b)
  const send = async (path: string, fields: Record<string, string>) => {
    setErr('')
    setBusy(true)
    try {
      await postForm(path, fields)
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e))
    } finally {
      setBusy(false)
      refresh()
      reloadAll()
    }
  }
  return (
    <div className="mb-3 space-y-1 text-sm">
      <label className="flex flex-wrap items-center gap-2">
        {t('Charging mode')}
        <select value={mode} disabled={busy || locked} onChange={(e) => send(`/car/mode/${e.target.value}`, {})}
          className="h-9 rounded-md border bg-transparent px-2 text-sm">
          {planned || mode === 'now' ? <option value="now">{t('Charge now')}</option> : null}
          <option value="later">{t(planned ? 'Charge later' : 'By hand')}</option>
          <option value="surplus">{t('Charge with surplus')}</option>
        </select>
      </label>
      {mode === 'surplus' ? (
        <>
          <div role="status">{surplusText(car.Surplus, t)}</div>
          <label className="flex flex-wrap items-center gap-2">
            {t('Allowed from the grid')}
            <select value={gridW} disabled={busy || locked} onChange={(e) => send('/car/surplus-grid', { watts: e.target.value })}
              className="h-9 rounded-md border bg-transparent px-2 text-sm">
              {gridSteps.map((w) => <option key={w} value={w}>{w} W</option>)}
            </select>
          </label>
          <Muted className="block">
            {t('Charges only from solar power the house would export, after the house battery. It starts and stops on the average of 5 minutes.')}{' '}
            {t('With power allowed from the grid it starts earlier and charges faster, and buys up to that much.')}
          </Muted>
        </>
      ) : null}
      <ErrorNote>{err ? t(err) : ''}</ErrorNote>
    </div>
  )
}

function ChargersCard({ car: loaded, ps, locked }: {
  car: SettingsPageData['Car']
  ps?: S
  locked: boolean
}) {
  const { t } = useI18n()
  const { app } = useAppState()
  const car = app?.Car ?? loaded // polled: the state follows a start or stop
  return (
    <ServiceCard id="chargers" title={t('Chargers')} configured={!!car?.Configured}>
      {car?.Configured ? (
        <>
          {car.Err ? <ErrorNote>{t(car.Err)}</ErrorNote> : null}
          {car.Mode === 'surplus' || (car.Chargers ?? []).some((ch) => ch.speed) ? <ChargingMode car={car} locked={locked} /> : null}
          {car.Cars?.length ? <CarControls cars={car.Cars} /> : null}
          <ul className="mb-2 space-y-1 text-sm">
            {(car.Chargers ?? []).map((ch) => (
              <ChargerRow key={ch.id} ch={ch} buttons={!car.Cars?.length} automatic={car.Mode === 'surplus' && !car.Manual} />
            ))}
          </ul>
          {(car.Chargers ?? []).some((ch) => ch.speed) ? (
            <Muted className="mb-2 block">
              {t('The charge speed is per phase. The plan counts on full speed, so a lower one charges the car more slowly than planned.')}
            </Muted>
          ) : null}
          {car.LastAt && !isZeroTime(car.LastAt) ? <Muted className="block">{ago(car.LastAt)}</Muted> : null}
        </>
      ) : (
        <Muted className="block">
          {t('No charger yet. A charger connects through its own bridge: zaptec-bridge for Zaptec, foxess-bridge for Fox ESS (see the README).')}
        </Muted>
      )}
      {ps ? (
        <div className="mt-4 border-t pt-4">
          <SettingsForm path="/planner/settings" submit={t('Save battery setting')} disabled={locked}
            values={{ car_battery: ps.car_battery || 'hold' }}
            note={locked ? <Muted>🔒 {t('Control is locked.')}</Muted> : undefined}>
            <SelectField name="car_battery" label="While the car charges" options={[
              { value: 'hold', label: t('Hold battery') },
              { value: 'nothing', label: t('Do nothing') },
            ]} />
            <Muted className="sm:col-span-2">
              {t('Do nothing lets the house battery follow its own plan. Its grid charging slows down or waits, so the house, the car and the battery together stay 10 A below the fuse set under Overcurrent guard.')}
            </Muted>
          </SettingsForm>
        </div>
      ) : null}
    </ServiceCard>
  )
}

function MQTTCard({ c, status }: { c: Credentials; status?: MQTTStatus }) {
  const { t } = useI18n()
  const prefix = status?.prefix || c.mqtt_prefix || 'solar_planner'
  const state = status?.state ?? 'off'
  const stateText: Record<MQTTStatus['state'], string> = {
    off: t('off'),
    connecting: t('connecting'),
    connected: t('connected'),
    error: t('error'),
  }
  return (
    <ServiceCard id="mqtt" title="MQTT" configured={!!c.mqtt_broker}>
      {c.mqtt_broker ? (
        <Muted className="mb-2 block">
          <span className={state === 'connected' ? 'text-emerald-600' : state === 'error' ? 'text-destructive' : 'text-yellow-600'}>
            ● {stateText[state]}
          </span>
          {status?.since && !isZeroTime(status.since) ? ` · ${ago(status.since)}` : ''}
          {status?.error ? ` · ${status.error}` : ''}
        </Muted>
      ) : null}
      <Muted className="mb-3 block">
        {t("Publishes the live values, the inverter's settings and the planner's state to your broker, and accepts changes on the /set topics. An empty broker turns MQTT off.")}
      </Muted>
      <SettingsForm path="/connections/mqtt" submit={t('Save MQTT')} successMsg="Saved."
        values={{
          mqtt_broker: c.mqtt_broker || '',
          mqtt_user: c.mqtt_user || '',
          mqtt_password: c.mqtt_password || '',
          mqtt_prefix: c.mqtt_prefix || '',
          mqtt_discovery: !!c.mqtt_discovery,
          mqtt_discovery_prefix: c.mqtt_discovery_prefix || '',
          mqtt_inverter_writes: !!c.mqtt_inverter_writes,
        }}>
        <TextField name="mqtt_broker" label="Broker" placeholder="192.168.1.10:1883 or mqtts://host" full />
        <TextField name="mqtt_user" label="Username" />
        <SecretField name="mqtt_password" label="Password" />
        <TextField name="mqtt_prefix" label="Topic prefix" placeholder="solar_planner" />
        <TextField name="mqtt_discovery_prefix" label="Discovery prefix" placeholder="homeassistant" />
        <CheckField name="mqtt_discovery" label="Home Assistant discovery" />
        <CheckField name="mqtt_inverter_writes" label="Accept inverter setting changes" />
        <Muted className="sm:col-span-2">
          {t('Inverter settings the planner manages (charge and discharge rates, stop levels, grid charge and the work mode slots) are refused while automatic control or an override is on. The planner topics (automatic control, manual override) follow the same rules as this page.')}
        </Muted>
        <Muted className="sm:col-span-2 font-mono">
          {`${prefix}/total/pv_power/state · ${prefix}/planner/override_mode/set · ${prefix}/inverter_1/work_mode_slot_2_start/set`}
        </Muted>
      </SettingsForm>
      {status?.last_command ? (
        <Muted className="mt-2 block">{t('Last command')}: {status.last_command}</Muted>
      ) : null}
    </ServiceCard>
  )
}

const TABS = ['planner', 'inverter', 'guard', 'connection', 'prices', 'forecast', 'car'] as const
type Tab = (typeof TABS)[number]

// The active tab lives in the URL hash so a reload or a shared link opens
// the same tab.
function tabFromHash(): Tab | null {
  const h = window.location.hash.slice(1)
  return (TABS as readonly string[]).includes(h) ? (h as Tab) : null
}

export default function Settings() {
  const { data, error, loading } = usePage<SettingsPageData>('/settings')
  const { t } = useI18n()
  const { app } = useAppState()
  const { data: integrations } = usePage<IntegrationState[]>('/integrations')
  const integ = (name: string) => integrations?.find((i) => i.Name === name)
  const locked = !!app?.AIOverrideActive
  const [tab, setTab] = useState<Tab | null>(tabFromHash)

  useEffect(() => {
    const onHash = () => setTab(tabFromHash())
    window.addEventListener('hashchange', onHash)
    return () => window.removeEventListener('hashchange', onHash)
  }, [])

  if (!data) {
    return loading ? <SettingsSkeleton /> : <ErrorNote>{error}</ErrorNote>
  }
  const c = data.Conn
  const showPlanner = data.PlannerEnabled && !!(data.PlannerSettings || data.Control)
  const available: Tab[] = [
    ...(showPlanner ? (['planner'] as Tab[]) : []),
    ...(showPlanner && data.PlannerSettings ? (['inverter', 'guard'] as Tab[]) : []),
    'connection',
    ...(c && data.PlannerEnabled ? (['prices'] as Tab[]) : []),
    ...(c ? (['forecast', 'car'] as Tab[]) : []),
  ]
  const active: Tab = tab && available.includes(tab) ? tab : available[0]

  const select = (v: unknown) => {
    const next = v as Tab
    setTab(next)
    history.replaceState(null, '', `#${next}`)
  }

  return (
    <div className="space-y-4">
      <ErrorNote>{error || data.ConnError || data.PlanError}</ErrorNote>

      <Tabs value={active} onValueChange={select}>
        <TabsList>
          {showPlanner ? <TabsTrigger value="planner">{t('Planner')}</TabsTrigger> : null}
          {showPlanner && data.PlannerSettings ? <TabsTrigger value="inverter">{t('Inverter')}</TabsTrigger> : null}
          {showPlanner && data.PlannerSettings ? <TabsTrigger value="guard">{t('Overcurrent guard')}</TabsTrigger> : null}
          <TabsTrigger value="connection">{t('Connection')}</TabsTrigger>
          {c && data.PlannerEnabled ? <TabsTrigger value="prices">{t('Prices')}</TabsTrigger> : null}
          {c ? <TabsTrigger value="forecast">{t('Forecast')}</TabsTrigger> : null}
          {c ? <TabsTrigger value="car">{t('Car')}</TabsTrigger> : null}
        </TabsList>

        {showPlanner ? (
          <TabsContent value="planner" className="space-y-4">
            {data.PlannerSettings ? <PlannerSettings ps={data.PlannerSettings} locked={locked} /> : null}
            {data.Control ? <Control ps={data.Control} locked={locked} /> : null}
          </TabsContent>
        ) : null}

        {showPlanner && data.PlannerSettings ? (
          <TabsContent value="inverter" className="space-y-4">
            <InverterCard ps={data.PlannerSettings} locked={locked} />
          </TabsContent>
        ) : null}

        {showPlanner && data.PlannerSettings ? (
          <TabsContent value="guard" className="space-y-4">
            <GuardCard ps={data.PlannerSettings} locked={locked} />
          </TabsContent>
        ) : null}

        <TabsContent value="connection" className="grid gap-4 items-start lg:grid-cols-2">
          {c ? <InverterConnectionCard c={c} /> : <ErrorNote>{data.ConnError || t('The connection credentials could not be read.')}</ErrorNote>}
          <RecordingCard />
          {c ? <MQTTCard c={c} status={data.MQTT} /> : null}
        </TabsContent>

        {c && data.PlannerEnabled ? (
          <TabsContent value="prices" className="space-y-4">
            <Card id="energidataservice">
              <CardHeader>
                <CardTitle>Energi Data Service</CardTitle>
                <CardAction>
                  <IntegrationSwitch state={integ('energidataservice')} />
                </CardAction>
              </CardHeader>
              <CardContent>
                <IntegrationStatus state={integ('energidataservice')} />
                <Muted>{t('Spot prices and tariffs. There are no credentials to set.')}</Muted>
                <SettingsForm
                  path="/connections/energidataservice"
                  submit={t('Save grid operator')}
                  successMsg="Saved."
                  values={{
                    price_area: c.price_area || data.DefaultPriceArea || 'DK2',
                    grid_operator: c.grid_operator || data.DefaultGridOperator || 'Cerius',
                  }}
                  note={
                    <Muted>
                      {t('The net tariff of this grid company is added to the spot price.')}{' '}
                      {t('DK1 is west of Storebælt (Jutland, Funen), DK2 east (Zealand, Lolland-Falster, Bornholm).')}
                    </Muted>
                  }
                >
                  <SelectField name="price_area" label="Price area"
                    options={(data.PriceAreas ?? ['DK1', 'DK2']).map((a) => ({ value: a, label: a }))} />
                  <SelectField name="grid_operator" label="Grid operator"
                    options={(data.GridOperators ?? []).map((op) => ({ value: op.name, label: op.name }))} />
                </SettingsForm>
              </CardContent>
            </Card>
          </TabsContent>
        ) : null}

        {c ? (
          <TabsContent value="forecast" className="grid gap-4 items-start lg:grid-cols-2">
            <ServiceCard id="solcast" title="Solcast" configured={!!c.solcast_api_key} integration={integ('solcast')}>
              <SettingsForm path="/connections/solcast" submit={t('Save Solcast')} successMsg="Saved and verified."
                values={{ solcast_api_key: c.solcast_api_key || '', solcast_resource_id: c.solcast_resource_id || '' }}>
                <SecretField name="solcast_api_key" label="API key" />
                <TextField name="solcast_resource_id" label="Resource ID" placeholder={t('empty = first site')} />
              </SettingsForm>
            </ServiceCard>

            <ServiceCard id="carnot" title="Carnot" configured={!!c.carnot_api_key} integration={integ('carnot')}>
              <SettingsForm path="/connections/carnot" submit={t('Save Carnot')} successMsg="Saved and verified."
                values={{ carnot_api_key: c.carnot_api_key || '', carnot_user: c.carnot_user || '', carnot_hours: c.carnot_hours || 48 }}>
                <SecretField name="carnot_api_key" label="API key" />
                <TextField name="carnot_user" label="User (e-mail)" />
                <NumberField name="carnot_hours" label="Forecast reach" unit="h" step="1" min="1" max="168" />
                <Muted className="block">
                  {t("Carnot's forecast fills this many hours after the last published spot price, and a plan ends at the first midnight after 48 hours. Once Energi Data Service publishes a price it replaces the forecast, and a plan that used the forecast for those hours is made again.")}
                </Muted>
              </SettingsForm>
            </ServiceCard>

            <ServiceCard id="ai" title="AI" configured={!!c.ai_provider} integration={integ('ai')}>
              <SettingsForm path="/connections/ai" submit={t('Save AI')} successMsg="Saved and verified."
                values={{
                  ai_provider: c.ai_provider || '',
                  ai_api_key: c.ai_api_key || '',
                  ai_model: c.ai_model || '',
                  ai_base_url: c.ai_base_url || '',
                }}>
                <SelectField name="ai_provider" label="Provider" options={[
                  { value: '', label: t('off') },
                  { value: 'deepseek', label: 'DeepSeek' },
                  { value: 'claude', label: 'Claude' },
                ]} />
                <SecretField name="ai_api_key" label="API key" />
                <TextField name="ai_model" label="Model" placeholder="deepseek-chat or claude-sonnet-4-5" />
                <TextField name="ai_base_url" label="Base URL (optional)" placeholder={t('default provider endpoint')} />
              </SettingsForm>
            </ServiceCard>
          </TabsContent>
        ) : null}

        {c ? (
          <TabsContent value="car" className="grid gap-4 items-start lg:grid-cols-2">
            <ChargersCard car={data.Car} ps={data.PlannerSettings} locked={locked} />
            <CarsCard chargers={data.Car?.Chargers ?? []} />
          </TabsContent>
        ) : null}
      </Tabs>
    </div>
  )
}
