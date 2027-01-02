import { usePage } from '@/lib/use-page'
import { RECORDER_REFRESH_MS } from '@/lib/recorder'
import { useI18n } from '@/lib/i18n'
import { ago } from '@/lib/format'
import { readingAgeMs, recorderHealth, recorderNote } from '@/lib/recorder'
import { cn } from '@/lib/utils'
import type { RecorderStatus } from '@/types/api'

const DOT: Record<string, string> = {
  ok: 'bg-emerald-500',
  late: 'bg-yellow-500',
  failed: 'bg-red-500',
}

/** The local recorder on the Health page: green while readings arrive, amber
 *  while it waits for the inverter to be set up or its feed is silent, red when it
 *  failed or stopped reading. The planner's history now always comes from the
 *  recorder, so a recording with nothing written is red, never a quiet "not running". A status
 *  that cannot be read is red too. */
export function RecorderRow() {
  const { data, loading } = usePage<RecorderStatus>('/recorder', { refreshMs: RECORDER_REFRESH_MS })
  const { t } = useI18n()
  if (!data) {
    // A missing row would be invisible exactly when the status cannot be
    // read, so a failed (or empty) answer is a red row.
    if (loading) return null
    return (
      <div id="recorder-health" className="mb-4 flex flex-wrap items-center gap-3 rounded-md border px-3 py-2 text-sm">
        <span data-testid="recorder-dot" data-state="failed" className={cn('inline-block size-2.5 rounded-full', DOT.failed)} />
        <span className="font-medium">{t('Data recording')}</span>
        <span className="text-red-500">{t('Recorder status could not be read')}</span>
      </div>
    )
  }
  const now = Date.now()
  const state = !data.available ? 'failed' : recorderHealth(data, now)
  const age = readingAgeMs(data, now)
  const note = !data.available ? 'The local recorder has not written anything yet' : recorderNote(data, now)
  return (
    <div id="recorder-health" className="mb-4 flex flex-wrap items-center gap-3 rounded-md border px-3 py-2 text-sm">
      <span data-testid="recorder-dot" data-state={state} className={cn('inline-block size-2.5 rounded-full', DOT[state])} />
      <span className="font-medium">{t('Data recording')}</span>
      <span className="text-muted-foreground">
        {data.state && age !== null ? ago(data.state.last_reading) : t('never')}
        {note ? ` · ${t(note)}` : ''}
      </span>
      {data.state?.phase === 'error' && data.state.last_error ? (
        <span className="text-xs text-red-500">{data.state.last_error}</span>
      ) : null}
    </div>
  )
}
