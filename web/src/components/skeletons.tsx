import { Skeleton } from '@/components/ui/skeleton'
import { Card, CardContent, CardHeader } from '@/components/ui/card'
import { cn } from '@/lib/utils'

// Loading placeholders shown on first load only (when a page has no data yet),
// so a refetch doesn't make the content flicker.

const range = (n: number) => Array.from({ length: Math.max(0, n) }, (_, i) => i)

export function ChartCardSkeleton({
  className,
  height = 300,
  title = true,
}: {
  className?: string
  height?: number
  title?: boolean
}) {
  return (
    <Card className={className}>
      <CardHeader>
        <div className="flex items-center justify-between gap-2">
          {title ? <Skeleton className="h-5 w-40" /> : <Skeleton className="h-5 w-24" />}
          <Skeleton className="h-8 w-28" />
        </div>
      </CardHeader>
      <CardContent>
        <Skeleton className="w-full" style={{ height }} />
      </CardContent>
    </Card>
  )
}

export function TableSkeleton({
  rows = 8,
  cols = 5,
  header = true,
}: {
  rows?: number
  cols?: number
  header?: boolean
}) {
  const widths = ['w-16', 'w-24', 'w-20', 'w-12', 'w-14', 'w-16', 'w-12', 'w-14']
  return (
    <div className="space-y-2">
      {header ? (
        <div className="flex items-center gap-3 border-b pb-2">
          {range(cols).map((c) => (
            <Skeleton key={c} className={cn('h-4 flex-1', widths[c % widths.length])} />
          ))}
        </div>
      ) : null}
      {range(rows).map((r) => (
        <div key={r} className="flex items-center gap-3">
          {range(cols).map((c) => (
            <Skeleton key={c} className="h-5 flex-1" />
          ))}
        </div>
      ))}
    </div>
  )
}

export function StatsSkeleton({ count = 4 }: { count?: number }) {
  return (
    <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
      {range(count).map((i) => (
        <div key={i} className="space-y-2 rounded-lg border p-3">
          <Skeleton className="h-3 w-20" />
          <Skeleton className="h-6 w-24" />
        </div>
      ))}
    </div>
  )
}

export function CardSkeleton({ rows = 4, className }: { rows?: number; className?: string }) {
  return (
    <Card className={className}>
      <CardHeader>
        <Skeleton className="h-5 w-36" />
      </CardHeader>
      <CardContent className="space-y-2">
        {range(rows).map((i) => (
          <Skeleton key={i} className={cn('h-4', i === rows - 1 ? 'w-2/3' : 'w-full')} />
        ))}
      </CardContent>
    </Card>
  )
}

// Overview: the energy flow diagram and the Energy card side by side, the
// charge plan chart and the planner table — the page's actual cards.
export function OverviewSkeleton() {
  return (
    <div className="space-y-4">
      <ChartCardSkeleton height={300} />
      <Card>
        <CardHeader>
          <Skeleton className="h-5 w-36" />
          <Skeleton className="mt-1 h-3 w-64" />
        </CardHeader>
        <CardContent>
          <TableSkeleton rows={6} cols={6} />
        </CardContent>
      </Card>
    </div>
  )
}

// A page with a chart and a table under it (prices, solar).
export function ChartPageSkeleton({ chartHeight = 260, rows = 8, cols = 5 }: {
  chartHeight?: number
  rows?: number
  cols?: number
}) {
  return (
    <div className="space-y-4">
      <ChartCardSkeleton height={chartHeight} />
      <Card>
        <CardContent className="pt-4">
          <TableSkeleton rows={rows} cols={cols} />
        </CardContent>
      </Card>
    </div>
  )
}

// A single card holding a table (plan, log, health).
export function TablePageSkeleton({ rows = 10, cols = 6 }: { rows?: number; cols?: number }) {
  return (
    <Card>
      <CardHeader>
        <Skeleton className="h-5 w-32" />
        <Skeleton className="mt-1 h-3 w-48" />
      </CardHeader>
      <CardContent>
        <TableSkeleton rows={rows} cols={cols} />
      </CardContent>
    </Card>
  )
}

// A card with stat tiles, a chart and a table (prices, solar).
export function StatsChartPageSkeleton({
  stats = 4,
  chartHeight = 260,
  rows = 6,
  cols = 5,
}: {
  stats?: number
  chartHeight?: number
  rows?: number
  cols?: number
}) {
  return (
    <Card>
      <CardHeader>
        <Skeleton className="h-5 w-40" />
        <Skeleton className="mt-1 h-3 w-64" />
      </CardHeader>
      <CardContent className="space-y-4">
        <StatsSkeleton count={stats} />
        <Skeleton className="w-full" style={{ height: chartHeight }} />
        <TableSkeleton rows={rows} cols={cols} />
      </CardContent>
    </Card>
  )
}

// Savings: totals, the cost breakdown and the per-day table.
export function SavingsSkeleton() {
  return (
    <Card>
      <CardHeader>
        <Skeleton className="h-5 w-28" />
        <Skeleton className="mt-1 h-3 w-72" />
      </CardHeader>
      <CardContent className="space-y-4">
        <StatsSkeleton />
        <div className="max-w-md space-y-2">
          <Skeleton className="h-4 w-52" />
          <TableSkeleton rows={4} cols={2} />
        </div>
        <div className="space-y-2">
          <Skeleton className="h-4 w-24" />
          <TableSkeleton rows={8} cols={9} />
        </div>
      </CardContent>
    </Card>
  )
}

// Settings: stacked form cards.
export function SettingsSkeleton() {
  return (
    <div className="space-y-4">
      <CardSkeleton rows={8} />
      <CardSkeleton rows={6} />
      <CardSkeleton rows={5} />
    </div>
  )
}
