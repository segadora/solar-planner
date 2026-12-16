import { usePage } from '@/lib/use-page'
import { SavingsSkeleton } from '@/components/skeletons'
import { useI18n } from '@/lib/i18n'
import { fixed, signed, dayDate } from '@/lib/format'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Stat, ErrorNote, Muted } from '@/components/common'
import { saved, solarSaved, batterySaved } from '@/types/api'
import { cn } from '@/lib/utils'
import type { SavingsPageData } from '@/types/api'

function kr(n: number) {
  return `${fixed(n, 2)} kr`
}

export default function Savings() {
  const { data, error, loading } = usePage<SavingsPageData>('/savings')
  const { t } = useI18n()
  const r = data?.Savings
  const all = r?.All

  if (loading && !data) return <SavingsSkeleton />

  return (
    <Card>
      <CardHeader>
        <CardTitle>{t('Savings')}</CardTitle>
        <Muted>{t('What the battery and planner saved compared with no solar and no battery.')}</Muted>
      </CardHeader>
      <CardContent className="space-y-4">
        <ErrorNote>{error || data?.SavingsError}</ErrorNote>
        {r && all && all.Periods ? (
          <>
            <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
              <Stat value={kr(saved(r.Today))} label={t('today')} negative={saved(r.Today) < 0} />
              <Stat value={kr(saved(r.Last7))} label={t('last 7 days')} negative={saved(r.Last7) < 0} />
              <Stat value={kr(saved(r.Month))} label={t('this month')} negative={saved(r.Month) < 0} />
              <Stat value={kr(saved(all))} label={t('in total')} negative={saved(all) < 0} />
            </div>

            <div className="max-w-md">
              <h3 className="mb-1 text-sm font-medium">{t('Where the savings come from')}</h3>
              <Table>
                <TableBody>
                  <TableRow>
                    <TableCell className="text-muted-foreground">
                      {t('Without solar and battery')}
                    </TableCell>
                    <TableCell className="text-right tabular-nums">{kr(all.CostNoSolar)}</TableCell>
                  </TableRow>
                  <TableRow>
                    <TableCell className="text-muted-foreground">
                      {t('With solar, no battery')}
                    </TableCell>
                    <TableCell className="text-right tabular-nums">{kr(all.CostSolarOnly)}</TableCell>
                  </TableRow>
                  <TableRow>
                    <TableCell className="text-muted-foreground">{t('Actual')}</TableCell>
                    <TableCell className="text-right tabular-nums">{kr(all.CostActual)}</TableCell>
                  </TableRow>
                  <TableRow>
                    <TableCell className="text-muted-foreground">
                      {t('Net into the battery')}
                    </TableCell>
                    <TableCell className="text-right tabular-nums">
                      {signed(all.BattKWh, 1)} kWh
                    </TableCell>
                  </TableRow>
                  <TableRow>
                    <TableCell className="font-medium">{t('Total saved')}</TableCell>
                    <TableCell className="text-right font-medium tabular-nums">
                      {kr(saved(all))}
                    </TableCell>
                  </TableRow>
                </TableBody>
              </Table>
            </div>

            <div>
              <h3 className="mb-1 text-sm font-medium">{t('Per day')}</h3>
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>{t('Day')}</TableHead>
                    <TableHead className="text-right">{t('Consumption')}</TableHead>
                    <TableHead className="text-right">{t('Solar')}</TableHead>
                    <TableHead className="text-right">{t('Bought')}</TableHead>
                    <TableHead className="text-right">{t('Sold')}</TableHead>
                    <TableHead className="text-right">{t('Battery net')}</TableHead>
                    <TableHead className="text-right">{t('Without solar')}</TableHead>
                    <TableHead className="text-right">{t('Actual cost')}</TableHead>
                    <TableHead className="text-right">{t('Solar saved')}</TableHead>
                    <TableHead className="text-right">{t('Battery saved')}</TableHead>
                    <TableHead className="text-right">{t('Total saved')}</TableHead>
                    <TableHead className="text-right">{t('7-day')}</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {(r.Days ?? []).map((d, i) => {
                    const batt = Math.round(d.BattKWh * 10) / 10
                    return (
                      <TableRow key={i}>
                        <TableCell>{dayDate(d.Date)}</TableCell>
                        <TableCell className="text-right tabular-nums">{fixed(d.LoadKWh, 1)}</TableCell>
                        <TableCell className="text-right tabular-nums">{fixed(d.PVKWh, 1)}</TableCell>
                        <TableCell className="text-right tabular-nums">{fixed(d.ImportKWh, 1)}</TableCell>
                        <TableCell className="text-right tabular-nums">{fixed(d.ExportKWh, 1)}</TableCell>
                        <TableCell
                          className="text-right tabular-nums"
                          title={t('Energy charged into the battery (+) or returned (−) during the day.')}
                        >
                          {batt === 0 ? '–' : fixed(batt, 1)}
                        </TableCell>
                        <TableCell className="text-right tabular-nums">{fixed(d.CostNoSolar, 2)}</TableCell>
                        <TableCell className="text-right tabular-nums">{fixed(d.CostActual, 2)}</TableCell>
                        <TableCell className="text-right tabular-nums">{fixed(solarSaved(d), 2)}</TableCell>
                        <TableCell className="text-right tabular-nums">{fixed(batterySaved(d), 2)}</TableCell>
                        <TableCell
                          className={cn(
                            'text-right font-medium tabular-nums',
                            saved(d) < 0 && 'text-red-500',
                          )}
                        >
                          {fixed(saved(d), 2)}
                        </TableCell>
                        <TableCell
                          className={cn('text-right tabular-nums', d.Rolling7 < 0 && 'text-red-500')}
                          title={t('Total saved over this day and the six before it.')}
                        >
                          {fixed(d.Rolling7, 2)}
                        </TableCell>
                      </TableRow>
                    )
                  })}
                </TableBody>
              </Table>
            </div>
          </>
        ) : !error && !data?.SavingsError ? (
          <Muted>{t('No measured periods with prices yet.')}</Muted>
        ) : null}
      </CardContent>
    </Card>
  )
}
