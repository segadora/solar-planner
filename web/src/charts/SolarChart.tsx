import {
  Area,
  CartesianGrid,
  ComposedChart,
  Line,
  ReferenceLine,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  YAxis,
} from 'recharts'
import type { SolarData, SolarPoint } from '../types'
import { formatTime, tr } from './shared'

function SolarTooltip({ active, payload }: any) {
  if (!active || !payload?.length) return null
  const p = payload[0].payload as SolarPoint
  return (
    <div className="chart-tip">
      <b>
        {formatTime(p.t)}–{formatTime(p.end)}
      </b>
      {p.hasForecast ? (
        <>
          <br />
          {tr('Forecast')} {p.p50.toFixed(2)} kW (P10–P90 {p.p10.toFixed(2)}–{p.p90.toFixed(2)})
        </>
      ) : null}
      {p.hasActual ? (
        <>
          <br />
          {tr('Actual')} {p.actual.toFixed(2)} kW
        </>
      ) : null}
    </div>
  )
}

export default function SolarChart({ data }: { data: SolarData }) {
  const points = (data.points || []).map((p) => ({
    ...p,
    band: Math.max(0, (p.p90 || 0) - (p.p50 || 0)),
    actualValue: p.hasActual ? p.actual : null,
  }))
  const maxKW = Math.max(0.5, ...points.map((p) => Math.max(p.p90 || 0, p.actual || 0)))
  return (
    <div className="chart-stack">
      <ResponsiveContainer width="100%" height={320}>
        <ComposedChart data={points} margin={{ top: 8, right: 14, bottom: 18, left: 0 }}>
          <CartesianGrid stroke="#eee" vertical={false} />
          <XAxis
            dataKey="t"
            type="number"
            domain={['dataMin', 'dataMax']}
            tickFormatter={(v) => formatTime(v)}
            tick={{ fontSize: 11 }}
            minTickGap={30}
          />
          <YAxis
            domain={[0, maxKW]}
            width={44}
            tickFormatter={(v) => v.toFixed(1)}
            tick={{ fontSize: 11 }}
          />
          <Tooltip content={<SolarTooltip />} />
          <Area
            dataKey="p50"
            stackId="band"
            stroke="none"
            fill="transparent"
            isAnimationActive={false}
          />
          <Area
            dataKey="band"
            stackId="band"
            stroke="none"
            fill="#f2a516"
            fillOpacity={0.25}
            isAnimationActive={false}
          />
          <Line
            dataKey="p50"
            stroke="#f2a516"
            strokeWidth={2}
            dot={false}
            isAnimationActive={false}
          />
          <Line
            dataKey="actualValue"
            stroke="#1f5fa8"
            strokeWidth={2}
            dot={false}
            connectNulls
            isAnimationActive={false}
          />
          <ReferenceLine x={data.now} stroke="#c0392b" strokeDasharray="3 3" />
        </ComposedChart>
      </ResponsiveContainer>
      <div className="chart-legend">
        <span className="sw p50" />
        {tr('forecast')}
        <span className="sw p90" />
        {tr('optimistic (P90)')}
        <span className="sw actual" />
        {tr('actual')}
        <span className="sw now" />
        {tr('now')}
      </div>
    </div>
  )
}
