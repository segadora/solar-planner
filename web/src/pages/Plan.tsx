import { useState } from 'react'
import { usePage } from '@/lib/use-page'
import { useI18n } from '@/lib/i18n'
import { dayTime, fixed } from '@/lib/format'
import { modeName } from '@/lib/modes'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Tag, StatusBadge, ErrorNote, Muted } from '@/components/common'
import { HoursSelect } from '@/components/HoursSelect'
import { PlanWarnings } from '@/components/PlanWarnings'
import { TablePageSkeleton } from '@/components/skeletons'
import { cn } from '@/lib/utils'
import type { PlanPageData } from '@/types/api'

export default function Plan() {
  const [range, setRange] = useState('24h')
  const { data, error, loading } = usePage<PlanPageData>(`/plan?range=${range}`)
  const { t } = useI18n()
  const slots = data?.Slots ?? []

  if (loading && !data) return <TablePageSkeleton rows={14} cols={11} />

  return (
    <div className="space-y-4">
    <Card>
      <CardHeader className="flex-row items-center justify-between gap-2">
        <div>
          <CardTitle>{t('Plan')}</CardTitle>
          <Muted>
            {data?.SlotsRange ? t(data.SlotsRange.Label) : ''} ·{' '}
            {t('%d rows shown').replace('%d', String(slots.length))}
          </Muted>
        </div>
        <HoursSelect value={range} onChange={setRange} />
      </CardHeader>
      <CardContent>
        <ErrorNote>{error || data?.PlannerError}</ErrorNote>
        <PlanWarnings warnings={data?.Plan?.Warnings} />
        {slots.length ? (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t('Time')}</TableHead>
                <TableHead>{t('Mode')}</TableHead>
                <TableHead>{t('Source')}</TableHead>
                <TableHead className="text-right">{t('Buy')}</TableHead>
                <TableHead className="text-right">{t('Sell')}</TableHead>
                <TableHead className="text-right">{t('PV kW')}</TableHead>
                <TableHead className="text-right">{t('Load kW')}</TableHead>
                <TableHead className="text-right">{t('Import')}</TableHead>
                <TableHead className="text-right">{t('Export')}</TableHead>
                <TableHead className="text-right">{t('Battery %')}</TableHead>
                <TableHead className="text-right">{t('Cost kr')}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {slots.map((s, i) => (
                <TableRow key={i} className={cn(s.Current && 'bg-muted')}>
                  <TableCell>{dayTime(s.Start)}</TableCell>
                  <TableCell>
                    <Tag cls={s.BatteryClass}>{t(modeName(s.Mode))}</Tag>
                    {s.CarKW > 0 ? <Tag cls="car">{t('Car charging')}</Tag> : null}
                  </TableCell>
                  <TableCell>
                    {s.Source === 'ai' ? (
                      <StatusBadge kind="ai">AI</StatusBadge>
                    ) : s.Source === 'manual' ? (
                      <StatusBadge kind="manual">{t('Manual')}</StatusBadge>
                    ) : (
                      <span className="text-muted-foreground">{t('auto')}</span>
                    )}
                  </TableCell>
                  <TableCell className="text-right tabular-nums" title={s.Forecast ? t('Carnot forecast') : ''}>
                    {s.Forecast ? '≈' : ''}
                    {fixed(s.Buy, 2)}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">{fixed(s.Sell, 2)}</TableCell>
                  <TableCell className="text-right tabular-nums">{fixed(s.PV, 1)}</TableCell>
                  <TableCell className="text-right tabular-nums">{fixed(s.Load, 1)}</TableCell>
                  <TableCell className="text-right tabular-nums">{fixed(s.Step.Import, 1)}</TableCell>
                  <TableCell className="text-right tabular-nums">{fixed(s.Step.Export, 1)}</TableCell>
                  <TableCell className="text-right tabular-nums">{fixed(s.SOC1, 0)}</TableCell>
                  <TableCell className="text-right tabular-nums">{fixed(s.Step.Cost, 2)}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        ) : !error && !data?.PlannerError ? (
          <Muted>{t('No half-hours in this range. Try "Next 48 h".')}</Muted>
        ) : null}
      </CardContent>
    </Card>
    </div>
  )
}
