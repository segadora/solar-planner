import {
  Bar,
  BarChart,
  CartesianGrid,
  Cell,
  ReferenceLine,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  YAxis,
} from 'recharts'
import type { PricePoint, PricesData } from '../types'
import { formatTime, tr } from './shared'

function tierColor(tier: string): string {
  if (tier === 'cheap') return '#2e9d4f'
  if (tier === 'dear') return '#d0543c'
  return '#e0b400'
}

function PriceTooltip({ active, payload }: any) {
  if (!active || !payload?.length) return null
  const p = payload[0].payload as PricePoint
  return (
    <div className="chart-tip">
      <b>
        {formatTime(p.t)}–{formatTime(p.end)}
        {p.forecast ? ' ' + tr('(forecast)') : ''}
      </b>
      <br />
      {p.total.toFixed(2)} kr/kWh
      <br />
      Spot {p.spot.toFixed(3)} · {tr('grid')} {p.grid.toFixed(3)}
      <br />
      {tr('Afgifter')} {p.system.toFixed(3)} · {tr('moms')} {p.vat.toFixed(3)}
      {p.markup ? ` · ${tr('markup')} ${p.markup.toFixed(3)}` : ''}
    </div>
  )
}

export default function PricesChart({ data }: { data: PricesData }) {
  const points = data.points || []
  const minY = Math.min(0, data.minY || 0)
  const maxY = Math.max(0.5, data.maxY || 0.5)
  return (
    <div className="chart-stack">
      <ResponsiveContainer width="100%" height={300}>
        <BarChart data={points} margin={{ top: 8, right: 14, bottom: 18, left: 0 }}>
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
            domain={[minY, maxY]}
            width={52}
            tickFormatter={(v) => v.toFixed(2)}
            tick={{ fontSize: 11 }}
          />
          <Tooltip content={<PriceTooltip />} />
          <ReferenceLine y={0} stroke="#999" />
          {points
            .filter((p) => new Date(p.t).getHours() === 0 && new Date(p.t).getMinutes() === 0)
            .map((p, i) => (
              <ReferenceLine key={`day-${i}`} x={p.t} stroke="#ddd" />
            ))}
          <Bar dataKey="total" isAnimationActive={false}>
            {points.map((p, i) => (
              <Cell key={i} fill={tierColor(p.tier)} fillOpacity={p.forecast ? 0.45 : 1} />
            ))}
          </Bar>
          <ReferenceLine x={data.now} stroke="#c0392b" strokeDasharray="3 3" />
          {data.forecastFrom ? (
            <ReferenceLine x={data.forecastFrom} stroke="#555" strokeDasharray="2 3" />
          ) : null}
        </BarChart>
      </ResponsiveContainer>
      <div className="chart-legend">
        <span className="sw cheap" />
        {tr('cheapest third')}
        <span className="sw mid" />
        {tr('middle')}
        <span className="sw dear" />
        {tr('most expensive third')}
        <span className="sw fc" />
        {tr('Carnot forecast')}
        <span className="sw now" />
        {tr('now')}
      </div>
    </div>
  )
}
