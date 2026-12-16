import { useI18n } from '@/lib/i18n'

// PlanWarnings renders the planner's warnings.
export function PlanWarnings({ warnings }: { warnings?: string[] | null }) {
  const { t } = useI18n()

  const list = warnings ?? []
  if (!list.length) return null

  return (
    <div className="space-y-1">
      {list.map((w, i) => (
        <p key={i} className="flex flex-wrap items-center gap-2 text-sm text-yellow-600">
          <span>{t(w)}</span>
        </p>
      ))}
    </div>
  )
}
