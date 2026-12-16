import { usePage } from '@/lib/use-page'
import { StatsChartPageSkeleton } from '@/components/skeletons'
import { useI18n } from '@/lib/i18n'
import { fixed, signed, ago, isZeroTime } from '@/lib/format'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Stat, ErrorNote, Muted } from '@/components/common'
import SolarChart from '../charts/SolarChart'
import { cn } from '@/lib/utils'
import type { SolarPageData } from '@/types/api'

export default function Solar() {
  const { data, error, loading } = usePage<SolarPageData>('/solar')
  const { t } = useI18n()
  const f = data?.Forecast

  if (loading && !data) return <StatsChartPageSkeleton />

  return (
    <Card>
      <CardHeader>
        <CardTitle>{t('Solar forecast')}</CardTitle>
        {f ? (
          <Muted>
            Solcast · {f.SiteName} · {fixed(f.Capacity, 1)} kW
            {!isZeroTime(f.LastUpdated) ? ` · ${t('updated')} ${ago(f.LastUpdated)}` : ''}
          </Muted>
        ) : null}
      </CardHeader>
      <CardContent className="space-y-4">
        <ErrorNote>{error || data?.ForecastError || f?.LastError}</ErrorNote>
        {f?.NotConfigured ? (
          <Muted className="text-yellow-600">
            {t('No Solcast API key; showing measured PV only.')}
          </Muted>
        ) : null}
        {f && (f.HasData || f.HasActuals) ? (
          <>
            <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
              <Stat
                value={`${fixed(f.Today.KWh, 1)} kWh`}
                label={t('forecast today')}
                sub={`${fixed(f.Today.KWh10, 1)}–${fixed(f.Today.KWh90, 1)}`}
              />
              {f.Today.HasActual ? (
                <Stat value={`${fixed(f.Today.ActualKWh, 1)} kWh`} label={t('produced so far')} />
              ) : null}
              <Stat value={`${fixed(f.Remaining, 1)} kWh`} label={t('forecast remaining')} />
              <Stat value={`${fixed(f.NowKW, 1)} kW`} label={t('forecast now')} />
            </div>

            {data?.SolarChart ? <SolarChart data={data.SolarChart} /> : null}

            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t('Day')}</TableHead>
                  <TableHead className="text-right">{t('Forecast')}</TableHead>
                  <TableHead className="text-right">{t('Range (P10–P90)')}</TableHead>
                  <TableHead className="text-right">{t('Actual')}</TableHead>
                  <TableHead className="text-right">{t('Actual vs forecast')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {(f.Days ?? []).map((d, i) => (
                  <TableRow key={i} className={cn(d.IsToday && 'bg-muted')}>
                    <TableCell>{t(d.Label)}</TableCell>
                    <TableCell className="text-right tabular-nums">
                      {d.HasForecast ? `${fixed(d.KWh, 1)} kWh` : '–'}
                    </TableCell>
                    <TableCell className="text-right tabular-nums">
                      {d.HasForecast ? `${fixed(d.KWh10, 1)}–${fixed(d.KWh90, 1)}` : '–'}
                    </TableCell>
                    <TableCell className="text-right tabular-nums">
                      {d.HasActual ? `${fixed(d.ActualKWh, 1)} kWh` : '–'}
                    </TableCell>
                    <TableCell
                      className={cn(
                        'text-right tabular-nums',
                        d.HasCompare && (d.DiffPct >= 0 ? 'text-emerald-500' : 'text-red-500'),
                      )}
                    >
                      {d.HasCompare ? `${signed(d.DiffPct, 0)} %` : '–'}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </>
        ) : !error && !data?.ForecastError ? (
          <Muted>{t('No forecast stored yet.')}</Muted>
        ) : null}
      </CardContent>
    </Card>
  )
}
