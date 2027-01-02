import { usePage } from '@/lib/use-page'
import { RECORDER_REFRESH_MS } from '@/lib/recorder'
import { useI18n } from '@/lib/i18n'
import { ago, dayTime } from '@/lib/format'
import { bytes, readingAgeMs, recorderHealth, recorderNote } from '@/lib/recorder'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Badge } from '@/components/ui/badge'
import { ErrorNote, Muted } from '@/components/common'
import { SettingsForm, NumberField } from '@/components/settings/form'
import type { RecorderStatus } from '@/types/api'

/** What the form shows when the status cannot be read. */
const FALLBACK: Pick<RecorderStatus, 'retention'> = {
  retention: { recent_days: 14, archive_days: 0, minute_days: 0 },
}

function Row({ label, children }: { label: string; children: React.ReactNode }) {
  const { t } = useI18n()
  return (
    <div className="flex justify-between gap-4 text-sm">
      <span className="text-muted-foreground">{t(label)}</span>
      <span className="text-right tabular-nums">{children}</span>
    </div>
  )
}

function phaseLabel(data: RecorderStatus, t: (s: string) => string): string {
  const st = data.state
  if (!data.available || !st) return t('not running')
  if (st.phase === 'waiting') return t('waiting')
  if (st.phase === 'stalled') return t('stalled')
  if (st.phase === 'error') return t('error')
  return st.connected ? t('connected') : t('disconnected')
}

/** Settings → Connection: what the local recorder is doing, how much disk
 *  it uses and how long each tier is kept. The planner's history always comes
 *  from this recording. */
export function RecordingCard() {
  const { data, error, loading } = usePage<RecorderStatus>('/recorder', { refreshMs: RECORDER_REFRESH_MS })
  const { t } = useI18n()

  // The form must work when the status cannot be read, or retention could not
  // be saved exactly when something is wrong. The server still refuses
  // invalid values.
  const form = data ?? (loading ? undefined : FALLBACK)
  const st = data?.state
  const health = data ? recorderHealth(data, Date.now()) : 'late'
  const age = data ? readingAgeMs(data, Date.now()) : null
  const note = data?.available && st ? recorderNote(data, Date.now()) : ''

  return (
    <Card id="retention">
      <CardHeader>
        <CardTitle>{t('Retention')}</CardTitle>
        <Muted>
          {t('The recorder stores the inverter values every second in the database.')}
        </Muted>
      </CardHeader>
      <CardContent className="space-y-4">
        <ErrorNote>{error ? `${t('Recorder status could not be read')}: ${error}` : undefined}</ErrorNote>
        {data?.settings_error ? (
          <p className="text-sm text-yellow-500">
            {t(data.settings_error)}
          </p>
        ) : null}
        {data?.note ? <p className="text-sm text-yellow-500">{t(data.note)}</p> : null}
        {data ? (
          <>
            <div className="space-y-1">
              <Row label="Recorder">
                <Badge
                  variant={health === 'ok' ? 'secondary' : 'outline'}
                  data-health={health}
                  className={health === 'failed' ? 'text-red-500' : health === 'late' ? 'text-yellow-500' : undefined}
                >
                  {phaseLabel(data, t)}
                </Badge>
              </Row>
              {st ? <Row label="Source">{st.source === 'growatt' ? t('Growatt Modbus') : st.source}</Row> : null}
              {st ? <Row label="Last reading">{age === null ? t('never') : ago(st.last_reading)}</Row> : null}
              {st?.phase === 'error' && st.last_error ? <Row label="Last error">{st.last_error}</Row> : null}
              {data.available ? (
                <>
                  <Row label="Disk usage">{bytes(data.db_bytes + data.wal_bytes)}</Row>
                  <Row label="Recorded values (topics)">{data.metric_count}</Row>
                  {data.growth_per_year_bytes === null ? (
                    <p className="text-sm text-muted-foreground">
                      {t('The yearly growth has not been measured yet; the recorder measures it every 10 minutes.')}
                    </p>
                  ) : data.growth_per_year_bytes ? (
                    <p className="text-sm text-muted-foreground">
                      {t('Tiers kept forever grow by about %s a year at the current rate.').replace('%s', bytes(data.growth_per_year_bytes))}
                    </p>
                  ) : null}
                  {data.samples ? (
                    <Row label="Full resolution">
                      {dayTime(data.samples.from)} – {dayTime(data.samples.to)}
                    </Row>
                  ) : null}
                  {data.archive ? (
                    <Row label="Archive">
                      {dayTime(data.archive.from)} – {dayTime(data.archive.to)}
                    </Row>
                  ) : null}
                </>
              ) : (
                <Muted>{t('The recorder has not written anything yet. Check that the recorder service is running.')}</Muted>
              )}
              {data.available && !st && data.metric_count === 0 && !data.stats_at ? (
                <Muted>
                  {t('The recorder has started but nothing has been recorded yet. Check the recorder log and that the inverter is set up under Connections.')}
                </Muted>
              ) : null}
              {note && st && data.available ? (
                <p className={health === 'failed' ? 'text-sm text-red-500' : 'text-sm text-yellow-500'}>{t(note)}</p>
              ) : null}
            </div>

          </>
        ) : null}
        {form ? (
          <SettingsForm
            key={data ? 'status' : 'fallback'}
            path="/recorder/settings"
            submit={t('Save recording settings')}
            values={{
              recent_days: form.retention.recent_days,
              archive_days: form.retention.archive_days,
              minute_days: form.retention.minute_days,
            }}
            note={<Muted>{t('0 = keep forever. Full resolution rows are only deleted once they are archived.')}</Muted>}
          >
            <NumberField name="recent_days" label="Full resolution" unit="days" step="1" min="1" />
            <NumberField name="archive_days" label="Archive" unit="days" step="1" min="0" />
            <NumberField name="minute_days" label="1-minute averages" unit="days" step="1" min="0" />
          </SettingsForm>
        ) : null}
      </CardContent>
    </Card>
  )
}
