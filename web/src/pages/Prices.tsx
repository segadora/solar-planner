import { usePage } from '@/lib/use-page'
import { StatsChartPageSkeleton } from '@/components/skeletons'
import { useI18n } from '@/lib/i18n'
import { time, fixed, isZeroTime, ago } from '@/lib/format'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Table, TableBody, TableCell, TableRow } from '@/components/ui/table'
import { Stat, ErrorNote, Muted } from '@/components/common'
import PricesChart from '../charts/PricesChart'
import type { PricesPageData } from '@/types/api'

export default function Prices() {
  const { data, error, loading } = usePage<PricesPageData>('/prices')
  const { t } = useI18n()
  const p = data?.Prices

  if (loading && !data) return <StatsChartPageSkeleton />

  return (
    <Card>
      <CardHeader>
        <CardTitle>{t('Electricity price')}</CardTitle>
        {p ? (
          <Muted>
            Energi Data Service · {p.Area} · {p.GridName} ·{' '}
            {t('incl. tariffs, afgifter and moms')}
            {!isZeroTime(p.SpotUpdated) ? ` · ${t('updated')} ${ago(p.SpotUpdated)}` : ''}
          </Muted>
        ) : null}
      </CardHeader>
      <CardContent className="space-y-4">
        <ErrorNote>{error || data?.PricesError || p?.LastError}</ErrorNote>
        {p?.HasData && p.GridMissing ? (
          <ErrorNote>
            {t('No %s net tariff for some of these hours: those prices are too low and the plan uses them as they are.').replace(
              '%s',
              p.GridName,
            )}
          </ErrorNote>
        ) : null}
        {p?.HasData ? (
          <>
            <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
              {p.Now ? (
                <Stat
                  value={`${fixed(p.Now.Total, 2)}`}
                  label={`kr/kWh · ${t('now')} (${time(p.Now.Start)}–${time(p.Now.End)})`}
                />
              ) : null}
              {(p.Days ?? []).map((d, i) => (
                <Stat
                  key={i}
                  value={fixed(d.Avg, 2)}
                  label={`${t(d.Label)}${d.Forecast ? ` ${t('(forecast)')}` : ''}`}
                  sub={`${t('Min')} ${fixed(d.Min, 2)} · ${t('Max')} ${fixed(d.Max, 2)}`}
                />
              ))}
            </div>

            {p.Now ? (
              <div className="max-w-sm">
                <Table>
                  <TableBody>
                    <TableRow>
                      <TableCell className="text-muted-foreground">
                        {t('Spot')} ({p.Area})
                      </TableCell>
                      <TableCell className="text-right tabular-nums">{fixed(p.Now.Spot, 3)}</TableCell>
                    </TableRow>
                    <TableRow>
                      <TableCell className="text-muted-foreground">
                        {t('Net tariff')} ({p.GridName})
                      </TableCell>
                      <TableCell className="text-right tabular-nums">{fixed(p.Now.Grid, 3)}</TableCell>
                    </TableRow>
                    {p.Now.FeedIn > 0 ? (
                      <TableRow>
                        <TableCell className="text-muted-foreground">{t('Feed-in tariff')} ({p.GridName})</TableCell>
                        <TableCell className="text-right tabular-nums">{fixed(p.Now.FeedIn, 3)}</TableCell>
                      </TableRow>
                    ) : null}
                    <TableRow>
                      <TableCell className="text-muted-foreground">{t('Elafgift + Energinet')}</TableCell>
                      <TableCell className="text-right tabular-nums">{fixed(p.Now.System, 3)}</TableCell>
                    </TableRow>
                    {p.Now.Markup ? (
                      <TableRow>
                        <TableCell className="text-muted-foreground">{t('Supplier markup')}</TableCell>
                        <TableCell className="text-right tabular-nums">{fixed(p.Now.Markup, 3)}</TableCell>
                      </TableRow>
                    ) : null}
                    <TableRow>
                      <TableCell className="text-muted-foreground">{t('Moms')}</TableCell>
                      <TableCell className="text-right tabular-nums">{fixed(p.Now.VAT, 3)}</TableCell>
                    </TableRow>
                  </TableBody>
                </Table>
              </div>
            ) : null}

            {data?.PricesChart ? <PricesChart data={data.PricesChart} /> : null}

            {p.TomorrowMissing ? (
              <Muted>{t("Tomorrow's prices are published around 13:00.")}</Muted>
            ) : null}
          </>
        ) : !error && !data?.PricesError ? (
          <Muted>{t('No prices cached yet.')}</Muted>
        ) : null}
      </CardContent>
    </Card>
  )
}
