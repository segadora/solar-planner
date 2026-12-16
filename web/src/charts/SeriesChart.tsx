import { CartesianGrid, Line, LineChart, ResponsiveContainer, Tooltip, XAxis, YAxis } from 'recharts'
import type { InverterPoint } from '../types/api'
import { fixed } from '../lib/format'
import { formatTime } from './shared'

// SeriesTip is the hover box: the bucket's time and mean. The label follows
// the axis: a plain clock for the short ranges, the day with it beyond 48 h.
function SeriesTip({ active, payload, unit, dec, day }: any) {
  if (!active || !payload?.length) return null
  const p = payload[0].payload as InverterPoint
  const when = day
    ? new Date(p.t).toLocaleDateString(undefined, { weekday: 'short', day: 'numeric' }) + ' ' + formatTime(p.t)
    : formatTime(p.t)
  return (
    <div className="chart-tip">
      <b>{when}</b>
      <br />
      {fixed(p.v, dec)} {unit}
    </div>
  )
}

// SeriesChart draws one topic's stored history: a single line of bucketed
// means. `hours` is the window the points span; beyond 48 h the ticks carry
// the day too.
export default function SeriesChart({
  points,
  unit,
  dec,
  hours,
}: {
  points: InverterPoint[]
  unit: string
  dec: number
  hours: number
}) {
  const day = hours > 48
  return (
    <ResponsiveContainer width="100%" height={140}>
      <LineChart data={points} margin={{ top: 6, right: 8, bottom: 0, left: 0 }}>
        <CartesianGrid stroke="#eee" vertical={false} />
        <XAxis
          dataKey="t"
          type="number"
          domain={['dataMin', 'dataMax']}
          tickFormatter={(t) =>
            day
              ? new Date(t).toLocaleDateString(undefined, { weekday: 'short', day: 'numeric' }) +
                ' ' +
                formatTime(t)
              : formatTime(t)
          }
          tick={{ fontSize: 11 }}
          minTickGap={40}
        />
        <YAxis width={48} domain={['auto', 'auto']} tick={{ fontSize: 11 }} tickFormatter={(v) => fixed(v, dec)} />
        <Tooltip content={(props: any) => <SeriesTip {...props} unit={unit} dec={dec} day={day} />} />
        <Line dataKey="v" stroke="#1f5fa8" strokeWidth={1.5} dot={false} connectNulls isAnimationActive={false} />
      </LineChart>
    </ResponsiveContainer>
  )
}
