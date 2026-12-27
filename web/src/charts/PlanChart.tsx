import { useEffect, useMemo, useRef, useState } from 'react'
import {
  Bar,
  CartesianGrid,
  Cell,
  ComposedChart,
  Line,
  ReferenceArea,
  ReferenceLine,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  YAxis,
} from 'recharts'
import type { PlanData } from '../types'
import { PlanTooltip, formatDay, formatTime, modeColor, priceColor, tr } from './shared'

const HOUR = 60 * 60 * 1000

// How much of the time before "now" the chart opens with.
const LOOKBACK = 3 * HOUR

// planTicks labels the visible span every 6 hours, or every 12 when it is
// longer than a day and a half: the labels have to fit on a phone.
function planTicks(start: number, end: number): number[] {
  const step = end - start > 36 * HOUR ? 12 : 6
  const d = new Date(start)
  d.setMinutes(0, 0, 0)
  while (d.getTime() < start || d.getHours() % step !== 0) d.setHours(d.getHours() + 1)
  const ticks: number[] = []
  for (; d.getTime() <= end; d.setHours(d.getHours() + step)) ticks.push(d.getTime())
  return ticks
}

// midnights are the day changes inside (start, end).
function midnights(start: number, end: number): number[] {
  const d = new Date(start)
  d.setHours(24, 0, 0, 0)
  const out: number[] = []
  for (; d.getTime() < end; d.setDate(d.getDate() + 1)) out.push(d.getTime())
  return out
}

// priceTicks puts a few round ticks on the price axis, only up to the
// highest price (the axis itself goes higher to keep bars in the lower part).
function priceTicks(min: number, max: number): number[] {
  const step = max > 4 ? 2 : max > 2 ? 1 : 0.5
  const out: number[] = []
  for (let v = Math.ceil(min / step) * step; v <= max + 1e-9; v += step) out.push(Math.round(v * 10) / 10)
  return out
}

export default function PlanChart({ data }: { data: PlanData }) {
  const points = data.points || []
  // Load first is the default: it gets no band, so only the modes that differ
  // from it colour the chart.
  const blocks = (data.blocks || []).filter((b) => b.class !== 'loadfirst')
  const maxPrice = Math.max(
    0.5,
    data.maxPrice || 0,
    ...points.map((p) => p.buy || 0),
  )
  const minPrice = Math.min(0, ...points.map((p) => p.buy || 0))

  // Price bars use the lower part of the chart so the battery line stays readable.
  const priceTop = maxPrice * 1.8

  // Check if we have any actual SOC data
  const hasActualSOC = useMemo(() => points.some((p) => p.actualSoc !== undefined), [points])

  // The bars are one per price interval (15 min), so their width has to follow
  // the plot width instead of a fixed pixel size tuned for half-hour slots.
  // Until the first measurement the fallback width is used, so the first paint
  // is not a row of hairline bars.
  const socAxisW = 40
  const priceAxisW = 48
  const box = useRef<HTMLDivElement | null>(null)
  const [boxW, setBoxW] = useState(0)
  useEffect(() => {
    const el = box.current
    if (!el || typeof ResizeObserver === 'undefined') return
    const ro = new ResizeObserver(([entry]) => setBoxW(entry.contentRect.width))
    ro.observe(el)
    return () => ro.disconnect()
  }, [])

  // The viewport is the slice of the chart that is shown. It opens on the
  // whole plan: from shortly before "now" to the end. The user pans it by
  // dragging, to see earlier today; double-click goes back. It resets when
  // the chart's window changes (after midnight, or with a plan that ends at
  // another time), but is kept across the page's periodic refetches, which
  // bring a fresh copy of the same window.
  const [view, setView] = useState<[number, number] | null>(null)
  useEffect(() => setView(null), [data.start, data.end])
  const lo = view?.[0] ?? Math.max(data.start, data.now - LOOKBACK)
  const hi = view?.[1] ?? data.end
  const ticks = planTicks(lo, hi)

  // Dragging: the horizontal pointer movement becomes a time shift through
  // the plot's pixels per millisecond, and the viewport is moved by it,
  // never past the data's ends. The viewport where the drag began is kept
  // in the drag ref, so the shift is measured from there rather than from
  // the moving viewport. Dragging follows the hand: moving the pointer
  // right pulls the content right, which shows earlier times.
  const drag = useRef<{ x0: number; lo: number; hi: number } | null>(null)
  const shiftView = (from: [number, number], dx: number): [number, number] => {
    const plot = Math.max(1, (boxW || 720) - socAxisW - priceAxisW)
    const dt = (-dx * (from[1] - from[0])) / plot
    const clamped = Math.min(Math.max(dt, data.start - from[0]), data.end - from[1])
    return [from[0] + clamped, from[1] + clamped]
  }
  const startDrag = (e: React.PointerEvent<HTMLDivElement>) => {
    if (e.pointerType === 'mouse' && e.button !== 0) return
    drag.current = { x0: e.clientX, lo, hi }
    e.currentTarget.setPointerCapture(e.pointerId)
  }
  const moveDrag = (e: React.PointerEvent<HTMLDivElement>) => {
    if (!drag.current) return
    setView(shiftView([drag.current.lo, drag.current.hi], e.clientX - drag.current.x0))
  }
  const endDrag = () => {
    drag.current = null
  }

  // Bars fill the visible span, so panning keeps them
  // as wide as their price intervals are on screen.
  const barSize = useMemo(() => {
    const intervals = Math.max(1, (hi - lo) / (15 * 60 * 1000))
    const plot = Math.max(0, (boxW || 720) - socAxisW - priceAxisW)
    return Math.max(1.5, Math.min(12, (plot / intervals) * 0.85))
  }, [boxW, lo, hi])

  return (
    <div className="chart-stack">
      <div className="chart-axis-label">kr/kWh</div>
      <div
        ref={box}
        className="select-none touch-pan-y cursor-grab active:cursor-grabbing"
        onPointerDown={startDrag}
        onPointerMove={moveDrag}
        onPointerUp={endDrag}
        onPointerCancel={endDrag}
        onDoubleClick={() => setView(null)}
      >
      <ResponsiveContainer width="100%" height={300}>
        <ComposedChart data={points} margin={{ top: 8, right: 0, bottom: 0, left: 0 }} barCategoryGap={1}>
          <CartesianGrid stroke="#eee" vertical={false} yAxisId="soc" />
          <XAxis
            dataKey="t"
            type="number"
            domain={[lo, hi]}
            allowDataOverflow
            ticks={ticks}
            interval={0}
            // A midnight tick is named by its day, the rest by their time.
            tickFormatter={(v) => (new Date(v).getHours() === 0 ? formatDay(v) : formatTime(v))}
            tick={{ fontSize: 11 }}
            minTickGap={30}
          />
          <YAxis
            yAxisId="soc"
            domain={[0, 100]}
            width={40}
            tickFormatter={(v) => `${v}%`}
            tick={{ fontSize: 11 }}
          />
          <YAxis
            yAxisId="price"
            orientation="right"
            width={48}
            domain={[minPrice, priceTop]}
            allowDataOverflow
            ticks={priceTicks(minPrice, maxPrice)}
            tickFormatter={(v) => v.toFixed(1)}
            tick={{ fontSize: 11 }}
          />
          <Tooltip content={<PlanTooltip />} />
          {blocks.map((b, i) => (
            <ReferenceArea
              key={`${b.t}-${i}`}
              yAxisId="soc"
              x1={b.t}
              x2={b.end}
              y1={0}
              y2={100}
              fill={modeColor(b.class)}
              fillOpacity={0.28}
              stroke="none"
            />
          ))}
          {/* The car's sessions: a strip along the top, so the battery's
              mode under it stays visible. */}
          {(data.carBlocks || []).map((b) => (
            <ReferenceArea
              key={`car-${b.t}`}
              yAxisId="soc"
              x1={Math.max(b.t, lo)}
              x2={Math.min(b.end, hi)}
              y1={92}
              y2={100}
              fill={modeColor(b.class)}
              fillOpacity={0.9}
              stroke="none"
              className="car-session"
            />
          ))}
          <Bar yAxisId="price" dataKey="buy" isAnimationActive={false} barSize={barSize}>
            {points.map((p, i) => (
              <Cell key={i} fill={priceColor(p.buy, points)} fillOpacity={p.forecast ? 0.35 : 0.7} />
            ))}
          </Bar>
          {minPrice < 0 ? <ReferenceLine yAxisId="price" y={0} stroke="#999" /> : null}
          {/* Planned SOC: dashed line */}
          <Line
            yAxisId="soc"
            type="monotone"
            dataKey="soc"
            stroke="#1f5fa8"
            strokeWidth={2}
            strokeDasharray={hasActualSOC ? '6 3' : undefined}
            strokeOpacity={hasActualSOC ? 0.6 : 1}
            dot={false}
            isAnimationActive={false}
            connectNulls
          />
          {/* Actual SOC: solid line through the measured readings. Periods
              without one (the half hour in progress, a sparse history) are
              bridged with a straight line, so it is one line up to "now". */}
          {hasActualSOC && (
            <Line
              yAxisId="soc"
              type="monotone"
              dataKey="actualSoc"
              stroke="#1f5fa8"
              strokeWidth={2.5}
              dot={false}
              isAnimationActive={false}
              connectNulls
            />
          )}
          {/* A separator between the days, and "now". */}
          {midnights(data.start, data.end).map((t) => (
            <ReferenceLine key={t} className="day-break" yAxisId="soc" x={t} stroke="#bbb" strokeDasharray="4 4" />
          ))}
          {data.now >= data.start && data.now < data.end ? (
            <ReferenceLine yAxisId="soc" x={data.now} stroke="#c0392b" strokeDasharray="3 3" />
          ) : null}
          {data.forecastFrom ? (
            <ReferenceLine yAxisId="soc" x={data.forecastFrom} stroke="#555" strokeDasharray="2 3" />
          ) : null}
        </ComposedChart>
      </ResponsiveContainer>
      </div>
      <div className="chart-legend">
        <span className="sw loadfirst" title={tr('no band = Load first')} />
        {tr('Load first')}
        <span className="sw batfirst" />
        {tr('Battery first (grid charge)')}
        <span className="sw hold" />
        {tr('Battery first (hold)')}
        <span className="sw gridfirst" />
        {tr('Grid first')}
        <span className="sw car" />
        {tr('Car charging')}
        {hasActualSOC ? (
          <>
            <span className="sw soc" />
            {tr('actual battery %')}
            <span className="sw soc-planned" />
            {tr('planned battery %')}
          </>
        ) : (
          <>
            <span className="sw soc" />
            {tr('battery %')}
          </>
        )}
        <span className="sw price" />
        {tr('buy price')}
        {data.forecastFrom ? (
          <>
            <span className="sw price-forecast" />
            {tr('forecast price')}
          </>
        ) : null}
        <span className="sw now" />
        {tr('now')}
      </div>
    </div>
  )
}
