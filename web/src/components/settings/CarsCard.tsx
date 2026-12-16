// Settings → Car: the cars. Each car's state of charge is pushed by its own
// bridge; the plan charges the default car, or, once cars have chargers of
// their own, each of them, one at a time.
import { useCallback, useEffect, useState } from 'react'
import { getJSON } from '@/lib/api'
import { useI18n } from '@/lib/i18n'
import { ago, fixed } from '@/lib/format'
import { reloadAll } from '@/lib/use-page'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { Badge } from '@/components/ui/badge'
import { ErrorNote, Muted } from '@/components/common'
import { Field, TextInput } from '@/components/settings/form'
import type { Car, Charger } from '@/types/api'

async function send(method: string, path: string, body?: unknown) {
  const res = await fetch(`/api${path}`, {
    method,
    headers: body ? { 'Content-Type': 'application/json' } : undefined,
    body: body ? JSON.stringify(body) : undefined,
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`)
  return data
}

export function CarsCard({ chargers = [] }: { chargers?: Charger[] }) {
  const { t } = useI18n()
  const [cars, setCars] = useState<Car[]>([])
  const [err, setErr] = useState('')
  const [adding, setAdding] = useState(false)
  const load = useCallback(async () => {
    try {
      setCars((await getJSON<{ cars: Car[] }>('/cars')).cars ?? [])
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e))
    }
  }, [])
  useEffect(() => { void load() }, [load])
  const changed = async () => {
    setAdding(false)
    await load()
    reloadAll()
  }
  return (
    <Card>
      <CardHeader>
        <CardTitle>{t('Cars')}</CardTitle>
      </CardHeader>
      <CardContent className="space-y-3">
        <Muted className="block">
          {t("A bridge sends each car's state of charge, using the car's number (#). The plan charges the default car to its charge limit, but at least to 80 %, when a charger is connected. A battery capacity of 0 keeps it out of the plan.")}
        </Muted>
        <Muted className="block">
          {t('Give each car its own charger to plan them all. Only one car charges at a time, the one that must be ready first.')}
        </Muted>
        <ErrorNote>{err}</ErrorNote>
        {cars.map((c) => <CarRow key={c.id} car={c} chargers={chargers} onChange={changed} />)}
        {adding
          ? <CarRow chargers={chargers} onChange={changed} />
          : <Button size="sm" variant="outline" onClick={() => setAdding(true)}>{t('Add car')}</Button>}
      </CardContent>
    </Card>
  )
}

function CarRow({ car, chargers, onChange }: { car?: Car; chargers: Charger[]; onChange: () => void }) {
  const { t } = useI18n()
  const [err, setErr] = useState('')
  const run = async (f: () => Promise<void>) => {
    setErr('')
    try {
      await f()
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e))
    }
  }
  const save = (e: React.FormEvent<HTMLFormElement>) => {
    e.preventDefault()
    const f = new FormData(e.currentTarget)
    void run(async () => {
      await send(car ? 'PUT' : 'POST', car ? `/cars/${car.id}` : '/cars', {
        name: String(f.get('name') || ''),
        capacity_kwh: Number(f.get('capacity_kwh') || 0),
        max_kw: Number(f.get('max_kw') || 0),
        ready_by: String(f.get('ready_by') || ''),
        default: car?.default || f.get('default') === 'on',
        charger_id: String(f.get('charger_id') || ''),
      })
      onChange()
    })
  }
  const remove = () => run(async () => {
    if (!window.confirm(t('Delete this car?'))) return
    await send('DELETE', `/cars/${car!.id}`)
    onChange()
  })
  return (
    <form onSubmit={save} className="space-y-2 rounded-md border p-3">
      {car ? (
        <div className="flex flex-wrap items-center gap-2">
          <span className="font-medium">{car.name}</span>
          <Muted>#{car.id}</Muted>
          {car.default ? <Badge variant="secondary">{t('Default')}</Badge> : null}
          <Muted>
            {car.soc != null ? `🔋 ${fixed(car.soc, 0)} %` : t('unknown')}
            {car.seen_at ? ` · ${t('last seen')} ${ago(car.seen_at)}` : ` · ${t('never seen')}`}
          </Muted>
        </div>
      ) : null}
      <div className="grid gap-2 sm:grid-cols-2">
        <Field label="Name"><TextInput name="name" defaultValue={car?.name ?? ''} required /></Field>
        <Field label="Car battery capacity"><TextInput name="capacity_kwh" type="number" step="0.1" min="0" defaultValue={car?.capacity_kwh ?? 0} /></Field>
        <Field label="Car charge power"><TextInput name="max_kw" type="number" step="0.1" min="0" defaultValue={car?.max_kw ?? 11} /></Field>
        <Field label="Ready by"><TextInput name="ready_by" type="time" defaultValue={car?.ready_by ?? ''} /></Field>
        <Field label="Charger">
          {/* the key redraws it once the chargers are known */}
          <select key={chargers.length} name="charger_id" defaultValue={car?.charger_id ?? ''}
            className="h-9 w-full rounded-md border bg-transparent px-2 text-sm">
            <option value="">{t('None')}</option>
            {chargers.map((ch) => <option key={ch.id} value={ch.id}>{ch.name || ch.id}</option>)}
            {car?.charger_id && !chargers.some((ch) => ch.id === car.charger_id)
              ? <option value={car.charger_id}>{car.charger_id}</option>
              : null}
          </select>
        </Field>
      </div>
      {car && !car.default ? (
        <label className="flex items-center gap-2 text-sm"><input type="checkbox" name="default" />{t('Default')}</label>
      ) : null}
      <ErrorNote>{err}</ErrorNote>
      <div className="flex flex-wrap gap-2">
        <Button size="sm" type="submit">{t('Save')}</Button>
        {car ? (
          <>
            <Button size="sm" type="button" variant="outline" onClick={remove}>{t('Delete')}</Button>
          </>
        ) : null}
      </div>
    </form>
  )
}
