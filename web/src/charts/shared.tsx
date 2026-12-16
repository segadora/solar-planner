import type { PlanPoint } from '../types'
import { currentLang, t as translate } from '../lib/i18n'

/** tr translates a chart UI string via the shared i18n table. */
export function tr(s: string): string {
  return translate(s)
}

function loc(): string | undefined {
  return currentLang() === 'da' ? 'da-DK' : undefined
}

export function formatTime(t: number): string {
  return new Date(t).toLocaleTimeString(loc(), { hour: '2-digit', minute: '2-digit', hour12: false })
}

/** formatDay names the day a midnight tick belongs to, so a chart spanning
 *  two days shows where tomorrow starts. */
export function formatDay(t: number): string {
  return new Date(t).toLocaleDateString(loc(), { weekday: 'short' })
}

export function formatRange(t: number, end: number): string {
  const a = new Date(t)
  const day = a.toLocaleDateString(loc(), { weekday: 'short' })
  return `${day} ${formatTime(t)}–${formatTime(end)}`
}

export function modeColor(cls: string): string {
  switch (cls) {
    case 'batfirst':
      return '#2e9d4f'
    case 'hold':
      return '#8fc9a0'
    case 'gridfirst':
      return '#7b4fd0'
    case 'car':
      return '#f08c00'
    default:
      return '#cfd8dc'
  }
}

export function priceColor(value: number, points: { buy: number }[]): string {
  const values = points.map((p) => p.buy).sort((a, b) => a - b)
  if (values.length === 0) return '#e0b400'
  const lo = values[Math.floor(values.length / 3)]
  const hi = values[Math.floor((2 * values.length) / 3)]
  if (value <= lo) return '#2e9d4f'
  if (value >= hi) return '#d0543c'
  return '#e0b400'
}

// sourceText shows compound sources such as "plan+car" without the plain
// automatic ones, e.g. " · bil"; empty when nothing is worth showing.
function sourceText(source?: string): string {
  const parts = (source ?? '')
    .split('+')
    .filter((s) => s && s !== 'auto' && s !== 'plan')
    .map((s) => tr(s))
  return parts.length ? ` · ${parts.join(' + ')}` : ''
}

export function PlanTooltip({ active, payload }: any) {
  if (!active || !payload?.length) return null
  const p = payload[0].payload as PlanPoint
  const batt = p.soc ?? p.actualSoc
  const battText = batt != null ? `${batt.toFixed(0)} %` : '—'
  // A plan row has a planned level and a mode. The first price-only row after
  // the plan end carries the closing level but no plan energy: no mode.
  const isPlan = p.soc != null && !!p.mode
  return (
    <div className="chart-tip">
      <b>{formatRange(p.t, p.end)}</b>
      <br />
      {p.mode ? `${tr(p.mode)} · ` : ''}
      {tr('battery')} {battText}
      {sourceText(p.source)}
      <br />
      {tr('Buy')} {p.buy.toFixed(2)} · {tr('sell')} {p.sell.toFixed(2)} kr/kWh
      {p.forecast ? ' ' + tr('(forecast)') : ''}
      {isPlan && (
        <>
          <br />
          PV {p.pv.toFixed(1)} kW · {tr('load')} {p.load.toFixed(1)} kW
          <br />
          {tr('Import')} {p.import.toFixed(1)} · {tr('export')} {p.export.toFixed(1)} kWh · {p.cost.toFixed(2)} kr
        </>
      )}
    </div>
  )
}
