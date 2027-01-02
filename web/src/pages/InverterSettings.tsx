import { useMemo, useState, type ReactNode } from 'react'
import { Cpu, Download, Lock, Pencil, TriangleAlert } from 'lucide-react'
import { useI18n } from '@/lib/i18n'
import { useHeldDraft, useLiveFeed, type FeedState } from '@/lib/live-feed'
import { timeSec } from '@/lib/format'
import { postForm } from '@/lib/api'
import { cn } from '@/lib/utils'
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Switch } from '@/components/ui/switch'
import { Badge } from '@/components/ui/badge'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { toast } from '@/components/ui/toast'
import { ErrorNote, Muted } from '@/components/common'
import { CardSkeleton } from '@/components/skeletons'
import type {
  InverterRegisterBlock,
  InverterRegistersData,
  InverterSetting,
  InverterSettingsData,
  InverterTouPeriod,
} from '@/types/api'

// Inverter → Settings: every documented holding register of the Growatt,
// decoded and editable, and the raw register dump, both live over a WebSocket
// (the server reads the inverter every few seconds while the page is open,
// and at once after a write). A field the user has focused or edited keeps
// their draft — live values never overwrite it — until it is saved or
// cancelled; the Value column keeps showing what the inverter has. The server
// decides what may be written (read-only environment, tripped guard, settings
// the planner owns while it runs); the page shows the same locks so a refused
// write is rare.

const PRIORITIES = ['Load first', 'Battery first', 'Grid first']

const selectClass =
  'border-input flex h-8 w-full items-center rounded-md border bg-transparent px-2.5 py-1 text-xs shadow-xs outline-none focus-visible:border-ring focus-visible:ring-1 focus-visible:ring-ring/50 disabled:cursor-not-allowed disabled:opacity-50 dark:bg-input/30'

/** The setting's value as text: option labels, units, special values. */
export function displayValue(s: InverterSetting, t: (k: string) => string): string {
  if (s.error || s.raw === null) return '–'
  switch (s.kind) {
    case 'enum': {
      const o = s.options?.find((o) => String(o.value) === s.value)
      return o ? t(o.label) : `${t('Unknown')} (${s.value})`
    }
    case 'bool':
      return s.value === '1' ? t('On') : s.value === '0' ? t('Off') : s.value
    case 'number': {
      const raw = s.count === 1 ? s.raw[0] : undefined
      const sp = s.special?.find((o) => o.value === raw)
      if (sp) return t(sp.label)
      return s.unit ? `${s.value} ${s.unit}` : s.value
    }
    case 'temp':
      return `${s.value} ${s.unit ?? '°C'}`
    case 'clock':
      return s.value.replace('T', ' ')
    default:
      return s.value || '–'
  }
}

/** The step of a number input: one count of the register. */
function step(s: InverterSetting): number {
  if (s.kind === 'temp') return 0.1
  return s.scale && s.scale > 0 ? s.scale : 1
}

/** postForm with the outcome as a toast; true when it worked. */
async function save(path: string, fields: Record<string, string>, t: (k: string) => string): Promise<boolean> {
  try {
    await postForm(path, fields)
    toast.add({ type: 'success', description: t('Written to the inverter') })
    return true
  } catch (e) {
    toast.add({ type: 'error', description: t((e as Error).message) })
    return false
  }
}

/** Why the page can't write a setting now, or undefined. The environment's
 *  read-only switch is not a reason here: the fields stay editable and a
 *  save shows the server's refusal instead. */
function lockReason(data: InverterSettingsData, managed: boolean, t: (k: string) => string): string | undefined {
  if (data.guardTripped) return t('The overcurrent guard is tripped')
  if (managed && data.managed) return t('The planner manages this while automatic control or an override is on')
  return undefined
}

/** Shown while a field holds the user's draft against live updates. */
function HeldNote({ dirty, onCancel }: { dirty: boolean; onCancel: () => void }) {
  const { t } = useI18n()
  if (!dirty) return null
  return (
    <div className="text-muted-foreground flex items-center gap-1 text-[11px]">
      <Pencil className="size-3" />
      {t('Editing: live updates are paused for this field.')}
      <Button size="xs" variant="link" className="h-auto p-0 text-[11px]" onClick={onCancel}>
        {t('Cancel')}
      </Button>
    </div>
  )
}

function SettingEditor({ s, locked }: { s: InverterSetting; locked: boolean }) {
  const { t } = useI18n()
  const { draft, dirty, saving, edit: setDraft, cancel, saved, focusProps } = useHeldDraft(s.value)
  const [busy, setBusy] = useState(false)

  if (s.readOnly || s.error || s.raw === null) return null

  const write = async (value: string) => {
    if (s.danger && !confirm(`${t(s.label)}: ${t('This can stop the inverter, the battery or the grid connection. Write it anyway?')}`))
      return
    setBusy(true)
    const ok = await save('/inverter/settings', { id: s.id, value }, t)
    setBusy(false)
    if (ok) saved()
  }
  const disabled = locked || busy
  const saveButton = (
    <Button size="sm" variant="outline" disabled={disabled || saving || draft === s.value || draft === ''} onClick={() => write(draft)}>
      {t('Save')}
    </Button>
  )

  let input: ReactNode
  switch (s.kind) {
    case 'enum':
      input = (
        <select
          aria-label={t(s.label)}
          className={cn(selectClass, 'w-44')}
          value={draft}
          disabled={disabled}
          onChange={(e) => setDraft(e.target.value)}
        >
          {s.options?.some((o) => String(o.value) === s.value) ? null : <option value={s.value}>{`${t('Unknown')} (${s.value})`}</option>}
          {s.options?.map((o) => (
            <option key={o.value} value={String(o.value)}>
              {t(o.label)}
            </option>
          ))}
        </select>
      )
      break
    case 'bool':
      input = (
        <Switch
          aria-label={t(s.label)}
          checked={draft === '1'}
          disabled={disabled}
          onCheckedChange={(on) => setDraft(on ? '1' : '0')}
        />
      )
      break
    case 'clock':
      return (
        <div className="space-y-1">
          <div className="flex flex-wrap items-center gap-2" {...focusProps}>
            <Input
              aria-label={t(s.label)}
              type="datetime-local"
              step={1}
              className="h-8 w-52 text-xs"
              value={draft}
              disabled={disabled}
              onChange={(e) => setDraft(e.target.value.length === 16 ? `${e.target.value}:00` : e.target.value)}
            />
            {saveButton}
            <Button size="sm" variant="outline" disabled={disabled} onClick={() => write('now')}>
              {t('Set to the current time')}
            </Button>
          </div>
          <HeldNote dirty={dirty} onCancel={cancel} />
        </div>
      )
    default:
      input = (
        <Input
          aria-label={t(s.label)}
          type="number"
          inputMode="decimal"
          className="h-8 w-28 text-xs"
          min={s.min}
          max={s.max}
          step={step(s)}
          value={draft}
          disabled={disabled}
          onChange={(e) => setDraft(e.target.value)}
        />
      )
  }
  return (
    <div className="space-y-1">
      <div className="flex flex-wrap items-center gap-2" {...focusProps}>
        {input}
        {s.unit && (s.kind === 'number' || s.kind === 'temp') ? <span className="text-muted-foreground text-xs">{s.unit}</span> : null}
        {saveButton}
      </div>
      <HeldNote dirty={dirty} onCancel={cancel} />
    </div>
  )
}

function rangeHint(s: InverterSetting, t: (k: string) => string): string | undefined {
  if (s.readOnly || (s.kind !== 'number' && s.kind !== 'temp')) return undefined
  const unit = s.unit ? ` ${s.unit}` : ''
  let hint = `${s.min}–${s.max}${unit}`
  for (const sp of s.special ?? []) hint += `; ${sp.value} = ${t(sp.label)}`
  return hint
}

function SettingRow({ s, data }: { s: InverterSetting; data: InverterSettingsData }) {
  const { t } = useI18n()
  const reason = s.readOnly ? undefined : lockReason(data, !!s.managed, t)
  const hint = rangeHint(s, t)
  const regs = s.count > 1 ? `${s.reg}–${s.reg + s.count - 1}` : String(s.reg)
  return (
    <TableRow>
      <TableCell className="align-top whitespace-normal">
        <div className="flex flex-wrap items-center gap-1.5 font-medium">
          {t(s.label)}
          {s.managed ? <Badge variant="secondary">{t('Planner')}</Badge> : null}
          {s.danger ? (
            <Badge variant="destructive" className="gap-1">
              <TriangleAlert className="size-3" />
              {t('Caution')}
            </Badge>
          ) : null}
        </div>
        <div className="text-muted-foreground mt-0.5 text-[11px]">
          {t('Register')} {regs}
          {hint ? ` · ${hint}` : ''}
        </div>
        {s.note ? <div className="text-muted-foreground mt-0.5 text-[11px]">{t(s.note)}</div> : null}
      </TableCell>
      <TableCell className="align-top font-mono text-xs tabular-nums whitespace-normal" title={s.error ? t(s.error) : undefined}>
        {displayValue(s, t)}
        {s.error ? <div className="text-muted-foreground font-sans text-[11px]">{t(s.error)}</div> : null}
      </TableCell>
      <TableCell className="align-top">
        {s.readOnly ? (
          <Muted>{t('Read-only')}</Muted>
        ) : (
          <div className="space-y-1">
            <SettingEditor s={s} locked={!!reason} />
            {reason ? (
              <div className="text-muted-foreground flex items-center gap-1 text-[11px]">
                <Lock className="size-3" />
                {reason}
              </div>
            ) : null}
          </div>
        )}
      </TableCell>
    </TableRow>
  )
}

const samePeriod = (a: InverterTouPeriod, b: InverterTouPeriod) =>
  a.enabled === b.enabled && a.priority === b.priority && a.start === b.start && a.end === b.end

function TouRow({ p, data }: { p: InverterTouPeriod; data: InverterSettingsData }) {
  const { t } = useI18n()
  const { draft: d, dirty, saving, edit: setD, cancel, saved, focusProps } = useHeldDraft(p, samePeriod)
  const [busy, setBusy] = useState(false)
  const isPlanner = p.n <= data.plannerSlots
  const reason = lockReason(data, isPlanner, t)
  const disabled = !!reason || busy
  const changed = !samePeriod(d, p)
  const options = data.priorities?.length ? data.priorities : PRIORITIES
  const timePeriod = data.firmware === 'time_period'
  return (
    <TableRow {...focusProps}>
      <TableCell className="align-top">
        <div className="flex items-center gap-1.5 font-medium">
          {p.n}
          {isPlanner ? <Badge variant="secondary">{t('Planner')}</Badge> : null}
        </div>
        {reason ? (
          <div className="text-muted-foreground mt-0.5 flex items-center gap-1 text-[11px]">
            <Lock className="size-3" />
            {reason}
          </div>
        ) : null}
        <HeldNote dirty={dirty} onCancel={cancel} />
        {dirty && changed ? (
          <div className="text-muted-foreground text-[11px]">
            {t('On the inverter')}: {p.enabled ? t('On') : t('Off')}, {t(p.priority)} {p.start}–{p.end}
          </div>
        ) : null}
      </TableCell>
      <TableCell className="align-top">
        <Switch
          aria-label={t('Enabled')}
          checked={d.enabled}
          disabled={disabled}
          onCheckedChange={(on) => setD({ ...d, enabled: !!on })}
        />
      </TableCell>
      <TableCell className="align-top">
        <select
          aria-label={t('Priority')}
          className={cn(selectClass, 'w-36')}
          value={d.priority}
          disabled={disabled}
          onChange={(e) => setD({ ...d, priority: e.target.value })}
        >
          {options.map((m) => (
            <option key={m} value={m}>
              {t(m)}
            </option>
          ))}
          {options.includes(d.priority) ? null : (
            // A mode set in the Growatt app that can't be written (Idle).
            <option value={d.priority} disabled>
              {t(d.priority)}
            </option>
          )}
        </select>
      </TableCell>
      <TableCell className="align-top">
        <div className="flex items-center gap-1">
          <Input
            aria-label={t('Start')}
            type="time"
            className="h-8 w-28 text-xs"
            value={d.start}
            disabled={disabled}
            onChange={(e) => setD({ ...d, start: e.target.value })}
          />
          –
          <Input
            aria-label={t('End')}
            type="time"
            className="h-8 w-28 text-xs"
            value={d.end}
            disabled={disabled}
            onChange={(e) => setD({ ...d, end: e.target.value })}
          />
        </div>
        {timePeriod ? (
          <div className="text-muted-foreground mt-0.5 text-[11px]" title={t('Weekdays are set in the Growatt app; saving keeps them.')}>
            {p.days?.length ? p.days.map((w) => t(w)).join(', ') : t('Every day')}
          </div>
        ) : null}
      </TableCell>
      <TableCell className="align-top">
        <Button
          size="sm"
          variant="outline"
          disabled={disabled || saving || !changed || !d.start || !d.end}
          onClick={async () => {
            setBusy(true)
            const ok = await save(
              '/inverter/tou',
              { n: String(p.n), enabled: d.enabled ? 'on' : 'off', priority: d.priority, start: d.start, end: d.end },
              t,
            )
            setBusy(false)
            if (ok) saved()
          }}
        >
          {t('Save')}
        </Button>
      </TableCell>
    </TableRow>
  )
}

/** The feed's state and the time of its last read. */
function LiveBadge({ state, at }: { state: FeedState; at?: number }) {
  const { t } = useI18n()
  return (
    <div className="flex items-center gap-2">
      <Badge
        variant={state === 'live' ? 'default' : state === 'error' ? 'destructive' : 'secondary'}
        className={cn(state === 'live' && 'bg-emerald-600 hover:bg-emerald-600')}
      >
        {t('live')}
      </Badge>
      {at ? <span className="text-muted-foreground text-xs tabular-nums">{`${t('Read')} ${timeSec(at)}`}</span> : null}
    </div>
  )
}

function SettingsTab() {
  const { t } = useI18n()
  const { data, error, state, at } = useLiveFeed<InverterSettingsData>('/inverter/settings/live')
  if (!data && !error)
    return (
      <div className="space-y-4">
        <CardSkeleton rows={5} />
        <CardSkeleton rows={8} />
      </div>
    )
  if (!data) return <ErrorNote>{error ? t(error) : undefined}</ErrorNote>
  return (
    <div className="space-y-4">
      <div className="flex justify-end">
        <LiveBadge state={state} at={at} />
      </div>
      <ErrorNote>{error ? t(error) : undefined}</ErrorNote>
      {data.guardTripped ? <ErrorNote>{t('The overcurrent guard is tripped: reset it before changing inverter settings.')}</ErrorNote> : null}
      {data.errors?.map((e) => (
        <ErrorNote key={e}>{e}</ErrorNote>
      ))}
      <Card size="sm">
        <CardHeader>
          <CardTitle>{t('Time-of-use periods')}</CardTitle>
          <CardDescription>
            {data.managed && data.plannerSlots
              ? t('The planner runs the plan in period 1; the other periods are yours. Period 1 comes first while it is on.')
              : t('The inverter runs the first enabled period that covers the time of day; outside them it runs Load first.')}
          </CardDescription>
        </CardHeader>
        <CardContent>
          {data.tou ? (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t('Period')}</TableHead>
                  <TableHead>{t('Enabled')}</TableHead>
                  <TableHead>{t('Priority')}</TableHead>
                  <TableHead>{t('Time')}</TableHead>
                  <TableHead />
                </TableRow>
              </TableHeader>
              <TableBody>
                {data.tou.map((p) => (
                  <TouRow key={p.n} p={p} data={data} />
                ))}
              </TableBody>
            </Table>
          ) : (
            <Muted>{t(data.touError ?? 'No data')}</Muted>
          )}
        </CardContent>
      </Card>
      {data.groups.map((g) => (
        <Card key={g.id} size="sm">
          <CardHeader>
            <CardTitle>{t(g.title)}</CardTitle>
            {g.id === 'control' ? (
              <CardDescription>
                {t('Settings marked Planner are written by automatic control and apply to every Battery first or Grid first period.')}
              </CardDescription>
            ) : g.id === 'grid' ? (
              <CardDescription>{t("The grid code's protection limits, set by the installer; shown read-only.")}</CardDescription>
            ) : null}
          </CardHeader>
          <CardContent>
            <Table className="table-fixed">
              <TableHeader>
                <TableRow>
                  <TableHead className="w-[45%]">{t('Setting')}</TableHead>
                  <TableHead className="w-[20%]">{t('Value')}</TableHead>
                  <TableHead>{t('Change')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {g.settings.map((s) => (
                  <SettingRow key={s.id} s={s} data={data} />
                ))}
              </TableBody>
            </Table>
          </CardContent>
        </Card>
      ))}
    </div>
  )
}

const hex = (v: number) => '0x' + v.toString(16).toUpperCase().padStart(4, '0')
const s16 = (v: number) => (v >= 0x8000 ? v - 0x10000 : v)
const chars = (v: number) =>
  [v >> 8, v & 0xff].map((c) => (c >= 0x20 && c <= 0x7e ? String.fromCharCode(c) : '·')).join('')

function blockTitle(b: InverterRegisterBlock, t: (k: string) => string): string {
  return `${b.space === 'holding' ? t('Holding registers') : t('Input registers')} ${b.start}–${b.start + b.count - 1}`
}

function download(data: InverterRegistersData) {
  const at = new Date().toISOString().replace(/[:.]/g, '-')
  const blob = new Blob([JSON.stringify({ readAt: new Date().toISOString(), ...data }, null, 2)], { type: 'application/json' })
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = `growatt-registers-${at}.json`
  a.click()
  URL.revokeObjectURL(url)
}

function RawTab() {
  const { t } = useI18n()
  const { data: live, error, state, at } = useLiveFeed<InverterRegistersData>('/inverter/registers/live')
  const [filter, setFilter] = useState('')
  const [named, setNamed] = useState(false)
  // Paused: the snapshot taken when pausing stays on screen while the feed
  // goes on underneath.
  const [frozen, setFrozen] = useState<{ data?: InverterRegistersData; at?: number } | null>(null)
  const data = frozen ? frozen.data : live
  const loading = !live && !error
  const blocks = useMemo(() => {
    const q = filter.trim().toLowerCase()
    return (data?.blocks ?? []).map((b) => ({
      ...b,
      registers: b.registers.filter(
        (r) =>
          (!named || !!r.name) &&
          (!q || String(r.reg).startsWith(q) || (r.name ?? '').toLowerCase().includes(q) || hex(r.value).toLowerCase().includes(q)),
      ),
    }))
  }, [data, filter, named])

  return (
    <div className="space-y-4">
      <Card size="sm">
        <CardHeader>
          <CardTitle>{t('Raw registers')}</CardTitle>
          <CardDescription>
            {t('Every holding and input register range of the MOD TL3-XH as the inverter answers it, with the protocol’s name where it has one.')}
          </CardDescription>
          <CardAction className="flex items-center gap-2">
            <LiveBadge state={frozen ? 'connecting' : state} at={frozen ? frozen.at : at} />
            <Button size="sm" variant="outline" disabled={!live} onClick={() => setFrozen(frozen ? null : { data: live, at })}>
              {frozen ? t('Resume') : t('Pause')}
            </Button>
            <Button size="sm" variant="outline" disabled={!data} onClick={() => data && download(data)}>
              <Download className="size-4" />
              {t('Download JSON')}
            </Button>
          </CardAction>
        </CardHeader>
        <CardContent className="flex flex-wrap items-center gap-4">
          <Input
            aria-label={t('Filter')}
            placeholder={t('Filter by register, name or hex value')}
            className="h-8 max-w-xs text-xs"
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
          />
          <label className="flex items-center gap-2 text-sm">
            <Switch checked={named} onCheckedChange={(on) => setNamed(!!on)} />
            {t('Only documented registers')}
          </label>
        </CardContent>
      </Card>
      <ErrorNote>{error ? t(error) : undefined}</ErrorNote>
      {loading && !data ? <CardSkeleton rows={10} /> : null}
      {blocks.map((b) => (
        <Card key={`${b.space}-${b.start}`} size="sm">
          <CardHeader>
            <CardTitle>{blockTitle(b, t)}</CardTitle>
          </CardHeader>
          <CardContent>
            {b.error ? <ErrorNote>{b.error}</ErrorNote> : null}
            {b.registers.length ? (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>{t('Register')}</TableHead>
                    <TableHead>{t('Name')}</TableHead>
                    <TableHead className="text-right">{t('Hex')}</TableHead>
                    <TableHead className="text-right">{t('Unsigned')}</TableHead>
                    <TableHead className="text-right">{t('Signed')}</TableHead>
                    <TableHead>{t('Text')}</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody className="font-mono text-xs tabular-nums">
                  {b.registers.map((r) => (
                    <TableRow key={r.reg}>
                      <TableCell>{r.reg}</TableCell>
                      <TableCell className="font-sans whitespace-normal">{r.name ?? ''}</TableCell>
                      <TableCell className="text-right">{hex(r.value)}</TableCell>
                      <TableCell className="text-right">{r.value}</TableCell>
                      <TableCell className="text-right">{s16(r.value)}</TableCell>
                      <TableCell>{chars(r.value)}</TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            ) : (
              <Muted>{t('No registers')}</Muted>
            )}
          </CardContent>
        </Card>
      ))}
    </div>
  )
}

type Tab = 'settings' | 'raw'

export default function InverterSettings() {
  const { t } = useI18n()
  const [tab, setTab] = useState<Tab>(() => (location.hash === '#raw' ? 'raw' : 'settings'))
  return (
    <div className="space-y-4">
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2">
            <Cpu className="size-5" />
            {t('Inverter settings')}
          </CardTitle>
          <CardDescription>
            {t('Read and change the Growatt’s settings directly over Modbus. Changes are written at once and logged.')}
          </CardDescription>
        </CardHeader>
      </Card>
      <Tabs
        value={tab}
        onValueChange={(v) => {
          setTab(v as Tab)
          history.replaceState(null, '', `#${v}`)
        }}
      >
        <TabsList>
          <TabsTrigger value="settings">{t('Settings')}</TabsTrigger>
          <TabsTrigger value="raw">{t('Raw data')}</TabsTrigger>
        </TabsList>
        <TabsContent value="settings">
          <SettingsTab />
        </TabsContent>
        <TabsContent value="raw">
          <RawTab />
        </TabsContent>
      </Tabs>
    </div>
  )
}
