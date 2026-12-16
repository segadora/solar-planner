import type { ReactNode } from 'react'
import { useI18n } from '@/lib/i18n'
import { cn } from '@/lib/utils'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { AlertTriangle } from 'lucide-react'

// Mode tag colors, matching the old CSS classes.
const MODE_BG: Record<string, string> = {
  loadfirst: '#cfd8dc',
  batfirst: '#2e9d4f',
  hold: '#8fc9a0',
  gridfirst: '#7b4fd0',
  car: '#f08c00',
}
const MODE_FG: Record<string, string> = {
  loadfirst: '#1a1a1a',
  batfirst: '#ffffff',
  hold: '#143d22',
  gridfirst: '#ffffff',
  car: '#ffffff',
}

export function Tag({ cls, children }: { cls: string; children: ReactNode }) {
  return (
    <span
      className="inline-block rounded px-1.5 py-0.5 text-xs font-medium whitespace-nowrap"
      style={{ background: MODE_BG[cls] ?? '#cfd8dc', color: MODE_FG[cls] ?? '#1a1a1a' }}
    >
      {children}
    </span>
  )
}

const BADGE: Record<string, string> = {
  ok: 'bg-emerald-600 text-white',
  skipped: 'bg-neutral-500 text-white',
  failed: 'bg-red-600 text-white',
  ai: 'bg-indigo-600 text-white',
  manual: 'bg-orange-500 text-white',
}

export function StatusBadge({ kind, children }: { kind: string; children?: ReactNode }) {
  const { t } = useI18n()
  return (
    <span
      className={cn(
        'inline-block rounded px-1.5 py-0.5 text-xs font-medium whitespace-nowrap',
        BADGE[kind] ?? 'bg-neutral-500 text-white',
      )}
    >
      {children ?? t(kind)}
    </span>
  )
}

/** A labelled statistic tile. */
export function Stat({
  value,
  label,
  sub,
  negative,
  icon,
}: {
  value: ReactNode
  label: ReactNode
  sub?: ReactNode
  negative?: boolean
  icon?: ReactNode
}) {
  return (
    <div className="rounded-lg border bg-card p-3">
      <div className={cn('text-xl font-semibold tabular-nums', negative && 'text-red-500')}>
        {value}
      </div>
      <div className="text-muted-foreground mt-0.5 flex items-center gap-1.5 text-xs">
        {icon}
        {label}
      </div>
      {sub ? <div className="text-muted-foreground mt-0.5 text-[11px]">{sub}</div> : null}
    </div>
  )
}

export function ErrorNote({ children }: { children: ReactNode }) {
  if (!children) return null
  const { t } = useI18n()
  return (
    <Alert variant="destructive" className="my-2">
      <AlertTriangle />
      <AlertDescription>{typeof children === 'string' ? t(children) : children}</AlertDescription>
    </Alert>
  )
}

export function Muted({ children, className }: { children: ReactNode; className?: string }) {
  return <p className={cn('text-muted-foreground text-sm', className)}>{children}</p>
}

/** Translate helper for inline use in JSX. */
export function T({ children }: { children: string }) {
  const { t } = useI18n()
  return <>{t(children)}</>
}
