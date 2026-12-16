import { useState, type ComponentType } from 'react'
import { usePage } from '@/lib/use-page'
import { useI18n } from '@/lib/i18n'
import { useLive } from '@/lib/live'
import { fixed } from '@/lib/format'
import { Card, CardAction, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { ErrorNote, Muted } from '@/components/common'
import { CardSkeleton } from '@/components/skeletons'
import { cn } from '@/lib/utils'
import {
  Activity,
  Battery,
  BatteryCharging,
  Cpu,
  PlugZap,
  Sun,
  Zap,
} from 'lucide-react'
import SeriesChart from '../charts/SeriesChart'
import type { InverterHistoryData, InverterSeries } from '@/types/api'

// The page's cards, in display order. The battery figures are the totals the
// planner reads; a topic the inverter does not publish (or the recorder has not
// stored) has no series, and its card says "No data" instead of a graph.
const CARDS: { topic: string; label: string; icon: ComponentType<{ className?: string }>; dec: number }[] = [
  { topic: 'total/battery_power', label: 'Battery power', icon: BatteryCharging, dec: 0 },
  { topic: 'total/battery_state_of_charge', label: 'State of charge', icon: Battery, dec: 0 },
  { topic: 'inverter_1/pv_voltage_1', label: 'MPPT 1 voltage', icon: Sun, dec: 1 },
  { topic: 'inverter_1/pv_current_1', label: 'MPPT 1 current', icon: Sun, dec: 2 },
  { topic: 'inverter_1/pv_voltage_2', label: 'MPPT 2 voltage', icon: Sun, dec: 1 },
  { topic: 'inverter_1/pv_current_2', label: 'MPPT 2 current', icon: Sun, dec: 2 },
  { topic: 'total/pv_power', label: 'PV power', icon: Sun, dec: 0 },
  { topic: 'total/battery_current', label: 'Battery current', icon: Battery, dec: 2 },
  { topic: 'total/battery_voltage', label: 'Battery voltage', icon: Battery, dec: 1 },
  { topic: 'inverter_1/grid_voltage', label: 'Grid voltage phase 1', icon: PlugZap, dec: 0 },
  { topic: 'inverter_1/grid_voltage_2', label: 'Grid voltage phase 2', icon: PlugZap, dec: 0 },
  { topic: 'inverter_1/grid_voltage_3', label: 'Grid voltage phase 3', icon: PlugZap, dec: 0 },
  { topic: 'inverter_1/grid_frequency', label: 'Grid frequency', icon: Activity, dec: 2 },
  { topic: 'total/load_power', label: 'Load power', icon: Zap, dec: 0 },
]

// The ranges the buttons offer, in hours.
const RANGES: { hours: number; label: string }[] = [
  { hours: 6, label: '6 h' },
  { hours: 24, label: '24 h' },
  { hours: 72, label: '3 d' },
  { hours: 168, label: '7 d' },
  { hours: 720, label: '30 d' },
]

function HourButtons({ value, onChange }: { value: string; onChange: (v: string) => void }) {
  const { t } = useI18n()
  return (
    <div className="inline-flex rounded-md border">
      {RANGES.map(({ hours, label }, i) => (
        <Button
          key={hours}
          size="sm"
          variant={value === String(hours) ? 'secondary' : 'ghost'}
          aria-pressed={value === String(hours)}
          className={cn('px-3', i === 0 && 'rounded-r-none border-r', i > 0 && i < RANGES.length - 1 && 'rounded-none border-r', i === RANGES.length - 1 && 'rounded-l-none')}
          onClick={() => onChange(String(hours))}
        >
          {t(label)}
        </Button>
      ))}
    </div>
  )
}

// MetricCard is one topic: the live value (or the newest stored point) beside
// the label, the stored history below. Without a series the card says so.
function MetricCard({
  topic,
  label,
  icon: Icon,
  dec,
  series,
  hours,
}: {
  topic: string
  label: string
  icon: ComponentType<{ className?: string }>
  dec: number
  series?: InverterSeries
  hours: number
}) {
  const { t } = useI18n()
  const live = useLive()
  const m = live.metrics[topic]
  const points = series?.points ?? []
  const last = points[points.length - 1]
  const unit = m?.u || series?.unit || ''
  const value =
    m && typeof m.v === 'number'
      ? `${fixed(m.v, dec)} ${unit}`.trim()
      : last
        ? `${fixed(last.v, dec)} ${unit}`.trim()
        : undefined
  return (
    <Card size="sm">
      <CardHeader>
        <CardTitle className="flex items-center gap-1.5">
          <Icon className="text-muted-foreground size-4" />
          {t(label)}
        </CardTitle>
        {value ? <CardAction className="text-sm font-semibold tabular-nums">{value}</CardAction> : null}
      </CardHeader>
      <CardContent>
        {points.length ? (
          <SeriesChart points={points} unit={unit} dec={dec} hours={hours} />
        ) : (
          <div className="flex h-35 items-center justify-center">
            <Muted>{t('No data')}</Muted>
          </div>
        )}
      </CardContent>
    </Card>
  )
}

export default function Inverter() {
  const [hours, setHours] = useState('24')
  const { data, error, loading } = usePage<InverterHistoryData>(`/inverter?hours=${hours}`)
  const { t } = useI18n()

  if (loading && !data)
    return (
      <div className="grid gap-4 xl:grid-cols-2">
        {CARDS.map((c) => (
          <CardSkeleton key={c.topic} rows={2} />
        ))}
      </div>
    )
  const switching = loading && !!data

  return (
    <div className="space-y-4">
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2">
            <Cpu className="size-5" />
            {t('Inverter')}
          </CardTitle>
          <CardAction>
            <HourButtons value={hours} onChange={setHours} />
          </CardAction>
        </CardHeader>
      </Card>
      <ErrorNote>{error}</ErrorNote>
      <div aria-busy={switching} className={cn('grid gap-4 transition-opacity xl:grid-cols-2', switching && 'opacity-50')}>
        {CARDS.map((c) => (
          <MetricCard
            key={c.topic}
            {...c}
            series={data?.series?.[c.topic]}
            hours={Number(hours)}
          />
        ))}
      </div>
    </div>
  )
}
