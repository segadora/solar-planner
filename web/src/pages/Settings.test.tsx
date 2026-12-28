import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import Settings from './Settings'
import type { SettingsPageData } from '@/types/api'

vi.mock('@/lib/live', () => ({
  useLive: () => ({ metrics: {}, state: 'off' }),
}))
// The recorder card loads its own status; it has its own tests.
vi.mock('@/components/settings/RecordingCard', () => ({ RecordingCard: () => null }))

const json = (v: unknown) =>
  Promise.resolve({ ok: true, json: () => Promise.resolve(v) } as Response)

const page = (): SettingsPageData =>
  ({
    PlannerEnabled: true,
    PlannerSettings: {
      battery_kwh: 25, inverter_kw: 10, max_charge_rate: 80, max_stop_charge: 90,
      min_soc: 10, round_trip_eff: 90, sell_fee: 0.05,
      grid_first_enabled: false,
      load_days: 14, default_load_kw: 0.6, soc_drift_pct: 25,
      full_charge: true, full_charge_from: '04:00', auto_control: true, control_slot: 1,
      car_capacity_kwh: 0, car_max_kw: 0,
    },
    Control: { auto_control: true },
    SlotNumbers: [1, 2, 3, 4],
    DefaultGridOperator: 'Cerius',
    DefaultPriceArea: 'DK2',
    GridOperators: [{ name: 'Cerius' }],
    PriceAreas: ['DK1', 'DK2'],
    Conn: {
      solcast_api_key: '', solcast_resource_id: '',
      carnot_api_key: '', carnot_user: '', carnot_hours: 0, grid_operator: '', price_area: '',
      ai_provider: '', ai_api_key: '', ai_model: '', ai_base_url: '',
      growatt_host: '', growatt_unit: 1,
      mercedes_access_token: '', mercedes_refresh_token: '', mercedes_vin: '', mercedes_region: 'EMEA',
    },
    Car: {
      Configured: true, Active: false, Since: '', LastAt: '', Err: '',
      Chargers: [{ id: 'c1', name: 'Garage', operatingMode: 3, isOnline: true }],
      Mercedes: { Configured: false, SOC: null, SOCAt: '0001-01-01T00:00:00Z', VIN: '', Err: '', Disabled: false },
    },
  }) as unknown as SettingsPageData

beforeEach(() => {
  vi.stubGlobal('fetch', vi.fn((input: RequestInfo | URL) => {
    const url = new URL(String(input), 'http://localhost')
    if (url.pathname === '/api/settings') return json(page())
    if (url.pathname === '/api/integrations') return json([])
    return json({})
  }))
})

describe('Settings: Car tab', () => {
  it('renders the Chargers and Cars cards', async () => {
    render(<Settings />)
    // The page loads, then the Car tab (no i18n provider here: English).
    const car = await screen.findByText('Car')
    car.click()
    await screen.findByText('Chargers')
    expect(screen.getByText('Garage')).toBeTruthy()
    expect(screen.getByText('Charging')).toBeTruthy()
    expect(screen.getByText('Cars')).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Add car' })).toBeTruthy()
    // The Zaptec login belongs to the bridge now.
    expect(document.querySelector('[name="zaptec_password"]')).toBeNull()
  })

  it('starts one of several cars on its own charger', async () => {
    const data = page()
    data.Car!.Cars = [
      { ID: 1, Name: 'Blue', ChargerID: 'c1', ChargerName: 'Garage', OperatingMode: 3, SOC: 55, ReadyBy: '07:00', TargetSOC: 80 },
      { ID: 2, Name: 'Red', ChargerID: 'c2', ChargerName: 'Drive', OperatingMode: 2, SOC: null, ReadyBy: '', TargetSOC: 80 },
    ]
    vi.stubGlobal('fetch', vi.fn((input: RequestInfo | URL) => {
      const url = new URL(String(input), 'http://localhost')
      if (url.pathname === '/api/settings') return json(data)
      if (url.pathname === '/api/integrations') return json([])
      return json({})
    }))
    render(<Settings />)
    ;(await screen.findByText('Car')).click()
    expect(await screen.findByRole('button', { name: 'Stop Blue' })).toBeTruthy()
    screen.getByRole('button', { name: 'Start Red' }).click()
    await waitFor(() => {
      const call = (global.fetch as ReturnType<typeof vi.fn>).mock.calls.find(
        ([u]) => String(u).includes('/car/charge/start?charger=c2'),
      )
      if (!call) throw new Error('no start yet')
    })
  })

  // A house with only a charger: no inverter, no plan, no car.
  const chargerOnly = (chargers: unknown[]) => {
    const data = page()
    data.Car!.Chargers = chargers as typeof data.Car.Chargers
    delete data.PlanRun
    data.PlanError = 'no plan'
    const calls: { url: string; body: string }[] = []
    vi.stubGlobal('fetch', vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'http://localhost')
      if (init?.method === 'POST') calls.push({ url: url.pathname, body: String(init.body) })
      if (url.pathname === '/api/settings') return json(data)
      if (url.pathname === '/api/integrations') return json([])
      return json({})
    }))
    return calls
  }

  it('starts, stops and limits a charger without an inverter, plan or car', async () => {
    const calls = chargerOnly([
      { id: 'fox', name: 'Fox ESS', operatingMode: 2, isOnline: true, speed: { minA: 6, maxA: 16, limitA: 16 } },
      { id: 'zap', name: 'Zaptec', operatingMode: 3, isOnline: true },
    ])
    render(<Settings />)
    ;(await screen.findByText('Car')).click()
    const speed = await screen.findByRole('combobox', { name: 'Charge speed Fox ESS' }) as HTMLSelectElement
    expect(speed.value).toBe('16')
    expect([...speed.options].map((o) => o.value)).toEqual(['6', '7', '8', '9', '10', '11', '12', '13', '14', '15', '16'])
    // Only the charger that can do it has the control.
    expect(screen.queryByRole('combobox', { name: 'Charge speed Zaptec' })).toBeNull()
    fireEvent.change(speed, { target: { value: '10' } })
    await waitFor(() => expect(calls).toContainEqual({ url: '/api/car/limit', body: 'charger=fox&amps=10' }))
    await waitFor(() => expect((screen.getByRole('button', { name: 'Start Fox ESS' }) as HTMLButtonElement).disabled).toBe(false))
    screen.getByRole('button', { name: 'Start Fox ESS' }).click()
    await waitFor(() => expect(calls).toContainEqual({ url: '/api/car/charge/start', body: 'charger=fox' }))
    screen.getByRole('button', { name: 'Stop Zaptec' }).click()
    await waitFor(() => expect(calls).toContainEqual({ url: '/api/car/charge/stop', body: 'charger=zap' }))
  })

  it('chooses charging with surplus and says what it is doing', async () => {
    const data = page()
    data.Car!.Chargers = [
      { id: 'fox', name: 'Fox ESS', operatingMode: 2, isOnline: true, speed: { minA: 6, maxA: 16, limitA: 16 } },
    ] as typeof data.Car.Chargers
    data.Car!.TargetSOC = 0
    data.Car!.Mode = 'later'
    const calls: string[] = []
    const bodies: string[] = []
    vi.stubGlobal('fetch', vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'http://localhost')
      if (init?.method === 'POST') {
        calls.push(url.pathname)
        bodies.push(String(init.body))
        data.Car!.Mode = 'surplus'
        data.Car!.Surplus = { State: 'waiting', ChargerID: 'fox', AvgW: 2800, NeedW: 4140, Amps: 0 }
      }
      if (url.pathname === '/api/settings') return json(data)
      if (url.pathname === '/api/integrations') return json([])
      return json({})
    }))
    render(<Settings />)
    ;(await screen.findByText('Car')).click()
    const mode = await screen.findByRole('combobox', { name: 'Charging mode' }) as HTMLSelectElement
    expect([...mode.options].map((o) => o.text)).toEqual(['By hand', 'Charge with surplus'])
    fireEvent.change(mode, { target: { value: 'surplus' } })
    await waitFor(() => expect(calls).toEqual(['/api/car/mode/surplus']))
    await waitFor(() => expect(screen.getByRole('status').textContent)
      .toBe('Waiting for sun · surplus over 5 min: 2.8 kW, needs 4.1 kW'))
    expect((screen.getByRole('combobox', { name: 'Charge speed Fox ESS' }) as HTMLSelectElement).disabled).toBe(true)
    fireEvent.change(screen.getByRole('combobox', { name: 'Allowed from the grid' }), { target: { value: '800' } })
    await waitFor(() => expect(calls[1]).toBe('/api/car/surplus-grid'))
    expect(bodies[1]).toBe('watts=800')
  })

  it('shows an unknown charge speed and a refused one', async () => {
    chargerOnly([{ id: 'fox', name: 'Fox ESS', operatingMode: 3, isOnline: true, speed: { minA: 6, maxA: 16 } }])
    const ok = global.fetch
    vi.stubGlobal('fetch', vi.fn((input: RequestInfo | URL, init?: RequestInit) =>
      String(input).includes('/car/limit')
        ? Promise.resolve(new Response(JSON.stringify({ error: 'the charger said no' }), { status: 400 }))
        : ok(input, init)))
    render(<Settings />)
    ;(await screen.findByText('Car')).click()
    const speed = await screen.findByRole('combobox', { name: 'Charge speed Fox ESS' }) as HTMLSelectElement
    expect(speed.value).toBe('')
    fireEvent.change(speed, { target: { value: '8' } })
    expect(await screen.findByText('the charger said no')).toBeTruthy()
    expect(speed.value).toBe('')
  })

  it('saves what the battery does while the car charges', async () => {
    render(<Settings />)
    ;(await screen.findByText('Car')).click()
    ;(await screen.findByRole('button', { name: 'Save battery setting' })).click()
    await waitFor(() => {
      const call = (global.fetch as ReturnType<typeof vi.fn>).mock.calls.find(
        ([u]) => String(u).includes('/planner/settings'),
      )
      if (!call) throw new Error('no save yet')
      expect(String(call[1].body)).toContain('car_battery=hold')
    })
  })
})

describe('Settings: Automatic control', () => {
  it('saves the inverter firmware with automatic control, classic when none is saved', async () => {
    render(<Settings />)
    // An earlier test leaves another tab in the URL.
    ;(await screen.findByText('Planner')).click()
    await screen.findByText('Automatic control')
    const sel = document.querySelector('select[name="inverter_firmware"]') as HTMLSelectElement
    expect(sel).toBeTruthy()
    expect(sel.value).toBe('classic')
    expect([...sel.options].map((o) => o.value)).toEqual(['classic', 'time_period'])
    screen.getByRole('button', { name: 'Save automatic control' }).click()
    await waitFor(() => {
      const call = (global.fetch as ReturnType<typeof vi.fn>).mock.calls.find(
        ([u]) => String(u).includes('/api/control'),
      )
      if (!call) throw new Error('no save yet')
      expect(String(call[1].body)).toContain('inverter_firmware=classic')
      expect(String(call[1].body)).toContain('auto_control=on')
    })
  })
})

describe('Settings: Connection tab', () => {
  it('saves the inverter connection to the Growatt serial server, with no source to pick', async () => {
    render(<Settings />)
    ;(await screen.findByText('Connection')).click()
    await screen.findByText('Growatt (RS485 via serial server)')
    // The serial server is the only inverter connection: no source choice.
    expect(document.querySelector('[name="inverter_source"]')).toBeNull()

    const host = document.querySelector('input[name="growatt_host"]') as HTMLInputElement
    expect(host).toBeTruthy()
    host.value = '10.0.0.9:502'
    host.dispatchEvent(new Event('input', { bubbles: true }))
    host.closest('form')!.querySelector<HTMLButtonElement>('button[type="submit"]')!.click()
    await waitFor(() => {
      const call = (global.fetch as ReturnType<typeof vi.fn>).mock.calls.find(
        ([u]) => String(u).includes('/connections/inverter'),
      )
      if (!call) throw new Error('no inverter save yet')
      expect(String(call[1].body)).toContain('growatt_host=')
      expect(String(call[1].body)).toContain('growatt_unit=1')
      expect(String(call[1].body)).not.toContain('inverter_source')
    })
  })
})
