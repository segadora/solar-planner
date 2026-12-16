import { usePage } from '@/lib/use-page'
import { useI18n } from '@/lib/i18n'
import { Card, CardAction, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { ErrorNote, Muted } from '@/components/common'
import { OverrideDialog } from '@/components/OverrideDialog'
import { OverviewSkeleton } from '@/components/skeletons'
import { PlannerCard } from '@/components/PlannerCard'
import { IntegrationAlerts } from '@/components/overview/IntegrationAlerts'
import PlanChart from '../charts/PlanChart'
import { cn } from '@/lib/utils'
import { ChartLine } from 'lucide-react'
import type { OverviewData } from '@/types/api'

export default function Overview() {
  // The chart always covers today and tomorrow; the ±12 h viewport around
  // "now" is draggable inside it (see PlanChart).
  const { data, error, loading } = usePage<OverviewData>('/overview?chart=both')
  const { t, lang } = useI18n()

  if (loading && !data) return <OverviewSkeleton />

  const pc = data?.PlanChart
  const hasPoints = (pc?.points?.length ?? 0) > 0
  const hasPlanned = pc?.points?.some((p) => p.soc != null) ?? false
  // The days the chart spans, e.g. "fre. 21. nov. – lør. 22. nov.", so the
  // two-day window is visible at a glance.
  const loc = lang === 'da' ? 'da-DK' : 'en-GB'
  const from = data?.ChartRange ? Date.parse(data.ChartRange.From) : (pc?.start ?? NaN)
  const to = data?.ChartRange ? Date.parse(data.ChartRange.To) : (pc?.end ?? NaN)
  const dayFmt = { weekday: 'short', day: 'numeric', month: 'short' } as const
  const span = !Number.isNaN(from) && !Number.isNaN(to)
    ? `${new Date(from).toLocaleDateString(loc, dayFmt)} – ${new Date(to - 1).toLocaleDateString(loc, dayFmt)}`
    : ''
  const switching = loading && !!data

  return (
    <div className="space-y-4">
      <IntegrationAlerts items={data?.Integrations} />
      <ErrorNote>{error}</ErrorNote>
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2">
            <ChartLine className="size-5" />
            {t('Charge plan')}
            {span ? <span className="text-muted-foreground font-normal">· {span}</span> : null}
          </CardTitle>
          <CardAction className="flex items-center gap-2">
            <OverrideDialog />
          </CardAction>
        </CardHeader>
        <CardContent>
          {pc && hasPoints ? (
            <div aria-busy={switching} className={cn('transition-opacity', switching && 'opacity-50')}>
              {!hasPlanned ? <Muted className="mb-2">{t('Plan not built yet for this day')}</Muted> : null}
              <PlanChart data={pc} />
            </div>
          ) : (
            <Muted>{t('No plan yet.')}</Muted>
          )}
        </CardContent>
      </Card>

      {data ? (
        // The list always shows the whole plan; the chart only pans over
        // today and tomorrow (TestOverviewPlannerListIsNotLimitedByChartDay).
        <PlannerCard plan={data.Plan} blocks={data.TableBlocks ?? []} error={data.PlannerError} />
      ) : null}
    </div>
  )
}
