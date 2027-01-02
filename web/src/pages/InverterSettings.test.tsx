import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import InverterSettings, { displayValue } from './InverterSettings'
import type { InverterRegistersData, InverterSetting, InverterSettingsData } from '@/types/api'

function setting(p: Partial<InverterSetting> & Pick<InverterSetting, 'id' | 'label' | 'value'>): InverterSetting {
  return { group: 'inverter', reg: 1, count: 1, kind: 'number', scale: 1, min: 0, max: 100, raw: [Number(p.value) || 0], ...p }
}

function settingsData(over: Partial<InverterSettingsData> = {}): InverterSettingsData {
  return {
    groups: [
      {
        id: 'control',
        title: 'Battery control',
        settings: [
          setting({ id: 'battery_first_charge_rate', group: 'control', label: 'Battery first: charge power rate', value: '60', unit: '%', min: 1, managed: true, reg: 3047 }),
        ],
      },
      {
        id: 'inverter',
        title: 'Inverter',
        settings: [
          setting({ id: 'active_power_rate', label: 'Maximum active power', value: '255', unit: '%', reg: 3, special: [{ value: 255, label: 'Not limited' }] }),
          setting({ id: 'pv_start_voltage', label: 'PV start voltage', value: '250.0', unit: 'V', scale: 0.1, max: 1100, reg: 17, raw: [2500] }),
          setting({
            id: 'on_off',
            label: 'Switch on/off',
            kind: 'enum',
            value: '1',
            reg: 0,
            danger: true,
            options: [
              { value: 1, label: 'Inverter on' },
              { value: 0, label: 'Inverter off' },
            ],
          }),
        ],
      },
      {
        id: 'comm',
        title: 'Communication',
        settings: [setting({ id: 'com_address', label: 'Modbus address', value: '1', reg: 30, readOnly: true })],
      },
    ],
    tou: [
      { n: 1, enabled: true, priority: 'Battery first', start: '14:00', end: '14:29', raw: [0, 0] },
      { n: 2, enabled: false, priority: 'Load first', start: '00:00', end: '00:00', raw: [0, 0] },
      { n: 5, enabled: false, priority: 'Load first', start: '00:00', end: '00:00', raw: [0, 0] },
    ],
    readOnly: false,
    plannerSlots: 1,
    managed: true,
    guardTripped: false,
    ...over,
  }
}

const registers: InverterRegistersData = {
  blocks: [
    {
      space: 'input',
      start: 3000,
      count: 125,
      registers: [
        { reg: 3171, value: 50, name: 'State of charge (%)' },
        { reg: 3170, value: 0xffef, name: 'Battery current (signed, 0.1 A)' },
        { reg: 3172, value: 7000 },
      ],
    },
    { space: 'input', start: 3250, count: 125, registers: [], error: 'modbus exception 2 on function 4 (illegal data address)' },
  ],
}

// The page's data comes over WebSockets (live.Poller); this fake lets a test
// push a read.
class FakeWebSocket {
  static all: FakeWebSocket[] = []
  url: string
  onmessage: ((ev: { data: string }) => void) | null = null
  onclose: (() => void) | null = null
  closed = false
  constructor(url: string) {
    this.url = url
    FakeWebSocket.all.push(this)
  }
  close() {
    this.closed = true
  }
}

/** Push a read to the open socket for path. */
async function push(path: string, data: unknown) {
  await waitFor(() => expect(FakeWebSocket.all.some((w) => w.url.endsWith(path) && !w.closed && w.onmessage)).toBe(true))
  const ws = FakeWebSocket.all.filter((w) => w.url.endsWith(path) && !w.closed).at(-1)!
  act(() => ws.onmessage!({ data: JSON.stringify({ type: 'data', at: Date.parse('2026-12-06T21:00:00Z'), data }) }))
}

/** The settings with one setting's value (and raw) replaced. */
function withValue(d: InverterSettingsData, id: string, value: string, raw: number): InverterSettingsData {
  return {
    ...d,
    groups: d.groups.map((g) => ({ ...g, settings: g.settings.map((s) => (s.id === id ? { ...s, value, raw: [raw] } : s)) })),
  }
}

let posts: { path: string; body: Record<string, string> }[]

beforeEach(() => {
  posts = []
  FakeWebSocket.all = []
  vi.stubGlobal('WebSocket', FakeWebSocket)
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input), 'http://localhost')
      posts.push({ path: url.pathname, body: Object.fromEntries(new URLSearchParams(String(init?.body ?? ''))) })
      return Promise.resolve(new Response(JSON.stringify({ ok: true }), { headers: { 'Content-Type': 'application/json' } }))
    }),
  )
  history.replaceState(null, '', '/inverter/settings')
})

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

const SETTINGS = '/api/inverter/settings/live'

async function renderSettings(d: InverterSettingsData = settingsData()) {
  render(<InverterSettings />)
  await push(SETTINGS, d)
}

const pvRow = () => screen.getByText('PV start voltage').closest('tr')!
const pvInput = () => within(pvRow()).getByRole('spinbutton') as HTMLInputElement

describe('displayValue', () => {
  const t = (k: string) => k
  it('shows special values, units, options and unread settings', () => {
    expect(displayValue(setting({ id: 'a', label: 'A', value: '255', special: [{ value: 255, label: 'Not limited' }] }), t)).toBe('Not limited')
    expect(displayValue(setting({ id: 'a', label: 'A', value: '60', unit: '%' }), t)).toBe('60 %')
    expect(displayValue(setting({ id: 'a', label: 'A', kind: 'enum', value: '7', options: [{ value: 1, label: 'X' }] }), t)).toBe('Unknown (7)')
    expect(displayValue(setting({ id: 'a', label: 'A', kind: 'bool', value: '1' }), t)).toBe('On')
    expect(displayValue(setting({ id: 'a', label: 'A', kind: 'clock', value: '2026-12-06T21:05:09' }), t)).toBe('2026-12-06 21:05:09')
    expect(displayValue(setting({ id: 'a', label: 'A', value: '', raw: null, error: 'not readable' }), t)).toBe('–')
  })
})

describe('Inverter settings page', () => {
  it('shows the settings, locks the planner’s while it manages them, and writes the others', async () => {
    await renderSettings()
    expect(screen.getByText('Not limited')).toBeTruthy()
    expect(within(pvRow()).getByText('250.0 V')).toBeTruthy()

    // The planner's charge rate and period 1 are locked; the other periods
    // are the user's.
    const managed = screen.getByText('Battery first: charge power rate').closest('tr')!
    expect((within(managed).getByRole('spinbutton') as HTMLInputElement).disabled).toBe(true)
    expect(within(managed).getByText(/The planner manages this/)).toBeTruthy()
    const starts = screen.getAllByLabelText('Start') as HTMLInputElement[]
    expect(starts.map((s) => s.disabled)).toEqual([true, false, false])

    // A read-only setting has no editor.
    const ro = screen.getByText('Modbus address').closest('tr')!
    expect(within(ro).queryByRole('spinbutton')).toBeNull()

    // An ordinary number is written as typed.
    fireEvent.change(pvInput(), { target: { value: '260.5' } })
    fireEvent.click(within(pvRow()).getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(posts).toEqual([{ path: '/api/inverter/settings', body: { id: 'pv_start_voltage', value: '260.5' } }]))
  })

  it('follows live values until the user edits a field, then keeps the edit', async () => {
    const d = settingsData()
    await renderSettings(d)
    await push(SETTINGS, withValue(d, 'pv_start_voltage', '255.0', 2550))
    expect(pvInput().value).toBe('255.0')

    fireEvent.change(pvInput(), { target: { value: '260.5' } })
    await push(SETTINGS, withValue(d, 'pv_start_voltage', '270.0', 2700))
    // The draft stays; the value column shows the inverter's.
    expect(pvInput().value).toBe('260.5')
    expect(within(pvRow()).getByText('270.0 V')).toBeTruthy()
    expect(within(pvRow()).getByText(/live updates are paused/)).toBeTruthy()

    // Cancel hands the field back to the live value.
    fireEvent.click(within(pvRow()).getByRole('button', { name: 'Cancel' }))
    expect(pvInput().value).toBe('270.0')
    await push(SETTINGS, withValue(d, 'pv_start_voltage', '280.0', 2800))
    expect(pvInput().value).toBe('280.0')
  })

  it('holds a focused field and lets go on blur', async () => {
    const d = settingsData()
    await renderSettings(d)
    fireEvent.focus(pvInput())
    await push(SETTINGS, withValue(d, 'pv_start_voltage', '255.0', 2550))
    expect(pvInput().value).toBe('250.0')
    fireEvent.blur(pvInput())
    expect(pvInput().value).toBe('255.0')
  })

  it('keeps a saved value until the inverter shows the change', async () => {
    const d = settingsData()
    await renderSettings(d)
    fireEvent.change(pvInput(), { target: { value: '260.5' } })
    fireEvent.click(within(pvRow()).getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(posts).toHaveLength(1))
    fireEvent.blur(pvInput())
    // A read from before the write still has the old value: not shown in the field.
    await push(SETTINGS, d)
    expect(pvInput().value).toBe('260.5')
    await push(SETTINGS, withValue(d, 'pv_start_voltage', '260.5', 2605))
    expect(pvInput().value).toBe('260.5')
    // From then on the field follows the inverter again.
    await push(SETTINGS, withValue(d, 'pv_start_voltage', '261.0', 2610))
    expect(pvInput().value).toBe('261.0')
  })

  it('asks before a dangerous write and writes nothing when declined', async () => {
    const confirm = vi.fn(() => false)
    vi.stubGlobal('confirm', confirm)
    await renderSettings()
    const row = screen.getByText('Switch on/off').closest('tr')!
    fireEvent.change(within(row).getByRole('combobox'), { target: { value: '0' } })
    fireEvent.click(within(row).getByRole('button', { name: 'Save' }))
    expect(confirm).toHaveBeenCalledOnce()
    expect(posts).toEqual([])

    confirm.mockReturnValue(true)
    fireEvent.click(within(row).getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(posts).toEqual([{ path: '/api/inverter/settings', body: { id: 'on_off', value: '0' } }]))
  })

  it('writes a free time-of-use period as a whole and keeps it while edited', async () => {
    // Without automatic control or an override the periods are the user's.
    const d = settingsData({ managed: false })
    await renderSettings(d)
    const period5 = () => screen.getAllByLabelText('Start')[2].closest('tr')!
    fireEvent.click(within(period5()).getByRole('switch'))
    fireEvent.change(within(period5()).getByRole('combobox'), { target: { value: 'Grid first' } })
    fireEvent.change(within(period5()).getByLabelText('Start'), { target: { value: '17:00' } })
    // A live read meanwhile doesn't undo the edit.
    await push(SETTINGS, { ...d, tou: [d.tou![0], d.tou![1], { ...d.tou![2], start: '01:00', end: '01:29' }] })
    expect((within(period5()).getByLabelText('Start') as HTMLInputElement).value).toBe('17:00')
    expect(within(period5()).getByText(/On the inverter/)).toBeTruthy()
    fireEvent.change(within(period5()).getByLabelText('End'), { target: { value: '19:59' } })
    fireEvent.click(within(period5()).getByRole('button', { name: 'Save' }))
    await waitFor(() =>
      expect(posts).toEqual([
        { path: '/api/inverter/tou', body: { n: '5', enabled: 'on', priority: 'Grid first', start: '17:00', end: '19:59' } },
      ]),
    )
  })

  it('shows the time-period firmware’s weekdays and modes', async () => {
    const d = settingsData({
      managed: false,
      firmware: 'time_period',
      priorities: ['Load first', 'Battery first', 'Grid first', 'Idle charge'],
      tou: [
        { n: 1, enabled: true, priority: 'Battery first', start: '02:00', end: '04:00', raw: [0, 0] },
        { n: 2, enabled: true, priority: 'Idle charge', start: '06:00', end: '07:00', raw: [0, 0], days: ['Mon', 'Wed'] },
        { n: 5, enabled: false, priority: 'Idle', start: '20:00', end: '21:00', raw: [0, 0], days: ['Sat', 'Sun'] },
      ],
    })
    await renderSettings(d)
    const row = (i: number) => screen.getAllByLabelText('Start')[i].closest('tr')!
    expect(within(row(0)).getByText('Every day')).toBeTruthy()
    expect(within(row(1)).getByText('Mon, Wed')).toBeTruthy()
    const sel = within(row(1)).getByRole('combobox') as HTMLSelectElement
    expect(sel.value).toBe('Idle charge')
    expect([...sel.options].map((o) => o.value)).toEqual(['Load first', 'Battery first', 'Grid first', 'Idle charge'])
    // Idle, set in the app, is shown but can't be picked.
    const idle = within(row(2)).getByRole('combobox') as HTMLSelectElement
    expect(idle.value).toBe('Idle')
    expect([...idle.options].find((o) => o.value === 'Idle')!.disabled).toBe(true)
  })

  it('shows no weekdays on the classic firmware', async () => {
    await renderSettings(settingsData({ firmware: 'classic' }))
    expect(screen.queryByText('Every day')).toBeNull()
  })

  it('renders a read-only environment like any other: no banner, editable fields — the save is what the server refuses', async () => {
    await renderSettings(settingsData({ readOnly: true, managed: false }))
    expect(screen.queryByText(/the settings can be read but not changed/)).toBeNull()
    expect(pvInput().disabled).toBe(false)
  })

  it('shows a read error from the feed', async () => {
    render(<InverterSettings />)
    await waitFor(() => expect(FakeWebSocket.all.length).toBe(1))
    const ws = FakeWebSocket.all[0]
    act(() => ws.onmessage!({ data: JSON.stringify({ type: 'error', at: 0, error: 'no inverter is set up; enter the Growatt serial server address under Connections' }) }))
    expect(await screen.findByText(/no inverter is set up/)).toBeTruthy()
  })

  it('shows the raw registers live with their names, filtered and pausable', async () => {
    render(<InverterSettings />)
    fireEvent.click(await screen.findByRole('tab', { name: 'Raw data' }))
    await push('/api/inverter/registers/live', registers)
    expect(screen.getByText('State of charge (%)')).toBeTruthy()
    // Hex, unsigned and signed views of one register.
    const cur = screen.getByText('Battery current (signed, 0.1 A)').closest('tr')!
    expect(within(cur).getByText('0xFFEF')).toBeTruthy()
    expect(within(cur).getByText('65519')).toBeTruthy()
    expect(within(cur).getByText('-17')).toBeTruthy()
    expect(screen.getByText(/illegal data address/)).toBeTruthy()

    fireEvent.change(screen.getByLabelText('Filter'), { target: { value: 'state of' } })
    expect(screen.queryByText('Battery current (signed, 0.1 A)')).toBeNull()
    expect(screen.getByText('State of charge (%)')).toBeTruthy()

    fireEvent.change(screen.getByLabelText('Filter'), { target: { value: '' } })
    expect(screen.getByText('3172')).toBeTruthy()
    fireEvent.click(screen.getByRole('switch'))
    expect(screen.queryByText('3172')).toBeNull()
    fireEvent.click(screen.getByRole('switch'))

    // A live read changes the table; paused, it doesn't.
    const soc = (v: number) => ({
      blocks: [{ ...registers.blocks[0], registers: [{ reg: 3171, value: v, name: 'State of charge (%)' }] }],
    })
    await push('/api/inverter/registers/live', soc(51))
    expect(within(screen.getByText('State of charge (%)').closest('tr')!).getByText('0x0033')).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Pause' }))
    await push('/api/inverter/registers/live', soc(52))
    expect(within(screen.getByText('State of charge (%)').closest('tr')!).getByText('0x0033')).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Resume' }))
    expect(within(screen.getByText('State of charge (%)').closest('tr')!).getByText('0x0034')).toBeTruthy()
  })
})
