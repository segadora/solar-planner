import { currentLang } from './i18n'

// Formatting helpers. Numbers keep a '.' decimal (matching the Go printf
// output the old templates used); only dates/times follow the locale.

function locale(): string | undefined {
  return currentLang() === 'da' ? 'da-DK' : undefined
}

export function fixed(n: number | undefined | null, digits: number): string {
  const x = typeof n === 'number' ? n : Number(n)
  if (n === undefined || n === null || Number.isNaN(x)) return '–'
  return x.toFixed(digits)
}

export function signed(n: number | undefined | null, digits: number): string {
  const x = typeof n === 'number' ? n : Number(n)
  if (n === undefined || n === null || Number.isNaN(x)) return '–'
  return (x >= 0 ? '+' : '') + x.toFixed(digits)
}

export function time(t: string | number | Date | undefined): string {
  if (!t) return '–'
  const d = new Date(t)
  if (Number.isNaN(d.getTime())) return '–'
  return d.toLocaleTimeString(locale(), { hour: '2-digit', minute: '2-digit', hour12: false })
}

export function timeSec(t: string | number | Date | undefined): string {
  if (!t) return '–'
  const d = new Date(t)
  if (Number.isNaN(d.getTime())) return '–'
  return d.toLocaleTimeString(locale(), {
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
  })
}

/** Weekday + time, e.g. "Mon 15:04". */
export function dayTime(t: string | number | Date | undefined): string {
  if (!t) return '–'
  const d = new Date(t)
  if (Number.isNaN(d.getTime())) return '–'
  const wd = d.toLocaleDateString(locale(), { weekday: 'short' })
  return `${wd} ${time(d)}`
}

/** Weekday + day + month, e.g. "Mon 2 Jan". */
export function dayDate(t: string | number | Date | undefined): string {
  if (!t) return '–'
  const d = new Date(t)
  if (Number.isNaN(d.getTime())) return '–'
  return d.toLocaleDateString(locale(), { weekday: 'short', day: 'numeric', month: 'short' })
}

export function isZeroTime(t: string | undefined): boolean {
  if (!t) return true
  return t.startsWith('0001-01-01')
}

/** Relative "x min ago" / "x h y min ago" / "x days ago". English source
 * strings so the i18n table can translate them. */
export function ago(t: string | number | Date | undefined): string {
  if (!t) return '–'
  const d = new Date(t)
  if (Number.isNaN(d.getTime())) return '–'
  const ms = Date.now() - d.getTime()
  const min = Math.floor(ms / 60000)
  if (min < 1) return 'just now'
  if (min < 60) return `${min} min ago`
  const h = Math.floor(min / 60)
  if (h < 48) return `${h} h ${min % 60} min ago`
  return `${Math.floor(h / 24)} days ago`
}

/** Go time.Duration (nanoseconds) → "12 ms" / "1.3 s". */
export function dur(ns: number | undefined): string {
  if (!ns) return '0 ms'
  const s = ns / 1e9
  if (s < 1) return `${Math.round(ns / 1e6)} ms`
  return `${s.toFixed(1)} s`
}
