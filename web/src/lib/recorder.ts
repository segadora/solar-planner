import { isZeroTime } from '@/lib/format'
import type { RecorderStatus } from '@/types/api'

/** A running recorder is red when it says it is disconnected or its last
 *  reading is older than this. */
export const STALE_READING_MS = 2 * 60_000

export type RecorderHealth = 'ok' | 'late' | 'failed'

/** Age of the last reading in ms, or null when there has been none. */
/** How often a page showing the recorder status fetches it again: its age is
 *  measured against the clock, so a status fetched once goes stale on an open
 *  page (after STALE_READING_MS it read as "no reading for over 2 minutes"). */
export const RECORDER_REFRESH_MS = 10_000

export function readingAgeMs(s: RecorderStatus, nowMs: number): number | null {
  const t = s.state?.last_reading
  if (isZeroTime(t)) return null
  return nowMs - Date.parse(t!)
}

/** Health of the recording. Amber (late) while there is nothing to alarm
 *  about: the recorder never ran, is waiting for the inverter to be set up
 *  (a fresh install) or its feed is silent. Red when it failed, is
 *  disconnected or stopped reading. Green when readings arrive. */
export function recorderHealth(s: RecorderStatus, nowMs: number): RecorderHealth {
  if (!s.available || !s.state) return 'late'
  switch (s.state.phase) {
    case 'waiting':
    case 'stalled':
      return 'late'
    case 'error':
      return 'failed'
  }
  const age = readingAgeMs(s, nowMs)
  if (!s.state.connected || age === null || age > STALE_READING_MS) return 'failed'
  return 'ok'
}

/** A plain sentence (English source text, for t()) for what the recorder is
 *  doing, or '' when there is nothing to say. */
export function recorderNote(s: RecorderStatus, nowMs: number): string {
  if (!s.available || !s.state) return 'not running'
  switch (s.state.phase) {
    case 'waiting':
      return 'Waiting for the inverter to be set up under Connections'
    case 'stalled':
      return 'The inverter has sent nothing for 2 minutes'
    case 'error':
      return 'Recorder is not connected'
  }
  if (!s.state.connected) return 'Recorder is not connected'
  const age = readingAgeMs(s, nowMs)
  if (age === null || age > STALE_READING_MS) return 'Recorder: no reading for over 2 minutes'
  return ''
}

/** Human size with one decimal below 10 and none above, stepping to the next
 *  unit when rounding would reach 1024 (1048575 B is 1.0 MB, not 1024 KB). */
export function bytes(n: number): string {
  if (n < 1024) return `${n} B`
  const units = ['KB', 'MB', 'GB', 'TB']
  let v = n / 1024
  let i = 0
  const shown = (x: number) => (x < 10 ? x.toFixed(1) : x.toFixed(0))
  while (i < units.length - 1 && Number(shown(v)) >= 1024) {
    v /= 1024
    i++
  }
  return `${shown(v)} ${units[i]}`
}
