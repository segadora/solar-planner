import { useState } from 'react'
import { usePage, reloadAll } from '@/lib/use-page'
import { TablePageSkeleton } from '@/components/skeletons'
import { useI18n } from '@/lib/i18n'
import { postForm } from '@/lib/api'
import { ago, dayTime, dur, isZeroTime, time } from '@/lib/format'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Button } from '@/components/ui/button'
import { RecorderRow } from '@/components/RecorderRow'
import { StatusBadge, ErrorNote, Muted } from '@/components/common'
import { cn } from '@/lib/utils'
import type { HealthPageData, IntegrationState, JobHealth } from '@/types/api'

function dotState(j: JobHealth, integ?: IntegrationState): string {
  // A stopped job is grey, not late: nothing is scheduled until it starts.
  if (!j.Enabled) return 'stopped'
  // A switched-off integration never looks green, whatever the last run says.
  if (integ?.Disabled) return integ.Auto ? 'failed' : 'late'
  if (!j.HasRun) return 'late'
  if (j.Last.Status === 'failed') return 'failed'
  if (j.Late) return 'late'
  return 'ok'
}

/** What the integration behind a job is doing: disabled (red when it was
 *  automatic, amber when by hand) or backing off after a failure. */
function IntegrationNote({ s }: { s?: IntegrationState }) {
  const { t } = useI18n()
  if (!s) return null
  if (s.Disabled) {
    return s.Auto ? (
      <span className="text-xs text-red-500">{t('disabled automatically')}</span>
    ) : (
      <span className="text-xs text-yellow-500">{t('disabled')}</span>
    )
  }
  if (s.NextAttempt) {
    return <span className="text-xs text-yellow-500">{t('backing off until %s').replace('%s', time(s.NextAttempt))}</span>
  }
  return null
}

const DOT: Record<string, string> = {
  ok: 'bg-emerald-500',
  late: 'bg-yellow-500',
  failed: 'bg-red-500',
  stopped: 'bg-gray-400',
}

// JobControls is one job row's Start/Stop and Run now. Stop does not delete
// anything: the scheduled runs skip the job from its next scheduled time,
// and Start lets them run it again from there.
function JobControls({ j }: { j: JobHealth }) {
  const { t } = useI18n()
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string>()
  const act = async (path: string) => {
    setBusy(true)
    setError(undefined)
    try {
      await postForm(path, {})
      reloadAll()
    } catch (e) {
      setError((e as Error).message)
    } finally {
      setBusy(false)
    }
  }
  return (
    <div className="flex flex-col items-start gap-1">
      <div className="flex gap-1">
        <Button
          variant="outline"
          size="sm"
          disabled={busy}
          onClick={() => act(`/jobs/${j.Name}/stop`)}
        >
          {t('Stop')}
        </Button>
        <Button
          variant="outline"
          size="sm"
          disabled={busy}
          onClick={() => act(`/jobs/${j.Name}/start`)}
        >
          {t('Start')}
        </Button>
        <Button
          variant="outline"
          size="sm"
          disabled={busy}
          onClick={() => act(`/jobs/${j.Name}/run`)}
        >
          {t('Run now')}
        </Button>
      </div>
      {error ? <span className="text-xs text-red-500">{error}</span> : null}
    </div>
  )
}

export default function Health() {
  const { data, error, loading } = usePage<HealthPageData>('/health')
  const { t } = useI18n()

  if (loading && !data) return <TablePageSkeleton rows={8} cols={6} />

  return (
    <Card>
      <CardHeader>
        <CardTitle>{t('Health')}</CardTitle>
        <Muted>{t('Scheduled jobs: run by the web server.')}</Muted>
      </CardHeader>
      <CardContent>
        <ErrorNote>{error || data?.HealthError}</ErrorNote>
        <RecorderRow />
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead className="w-4"></TableHead>
              <TableHead>{t('Job')}</TableHead>
              <TableHead>{t('Schedule')}</TableHead>
              <TableHead>{t('Last run')}</TableHead>
              <TableHead>{t('Outcome')}</TableHead>
              <TableHead>{t('Last OK')}</TableHead>
              <TableHead>{t('Failures 24 h')}</TableHead>
              <TableHead></TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {(data?.Health ?? []).map((j) => {
              const integ = data?.Integrations?.[j.Name]
              const s = dotState(j, integ)
              return (
                <TableRow key={j.Name} className={j.Enabled ? '' : 'opacity-60'}>
                  <TableCell>
                    <span className={cn('inline-block size-2.5 rounded-full', DOT[s])} />
                  </TableCell>
                  <TableCell>
                    <div className="font-medium">{t(j.Title)}</div>
                    <code className="text-muted-foreground text-xs">{j.Name}</code>
                  </TableCell>
                  <TableCell>{t(j.Schedule)}</TableCell>
                  <TableCell>
                    {j.HasRun ? (
                      <div className="text-xs">
                        <div>{ago(j.Last.Started)}</div>
                        <div className="text-muted-foreground">
                          {dayTime(j.Last.Started)} · {t(j.Last.Source)} · {dur((new Date(j.Last.Finished).getTime() - new Date(j.Last.Started).getTime()) * 1e6)}
                        </div>
                      </div>
                    ) : (
                      <span className="text-muted-foreground">{t('never')}</span>
                    )}
                    {!j.Enabled ? <span className="text-muted-foreground"> · {t('stopped')}</span> : j.Late ? <span className="text-yellow-500"> · {t('late')}</span> : null}
                  </TableCell>
                  <TableCell className="whitespace-normal break-words">
                    <div className="flex flex-col gap-0.5">
                      {j.HasRun ? (
                        <>
                          <StatusBadge kind={j.Last.Status} />
                          {j.Last.Message ? (
                            <span className="text-muted-foreground text-xs">{t(j.Last.Message)}</span>
                          ) : null}
                        </>
                      ) : (
                        '–'
                      )}
                      <IntegrationNote s={integ} />
                    </div>
                  </TableCell>
                  <TableCell>{isZeroTime(j.LastOK) ? '–' : ago(j.LastOK)}</TableCell>
                  <TableCell className="tabular-nums">
                    {j.Failures24h} / {j.Runs24h}
                  </TableCell>
                  <TableCell>
                    <JobControls j={j} />
                  </TableCell>
                </TableRow>
              )
            })}
          </TableBody>
        </Table>
      </CardContent>
    </Card>
  )
}
