import { useState } from 'react'
import { Link } from 'react-router-dom'
import { TriangleAlert } from 'lucide-react'
import { useI18n } from '@/lib/i18n'
import { postForm } from '@/lib/api'
import { reloadAll } from '@/lib/use-page'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import type { IntegrationState } from '@/types/api'

function IntegrationAlert({ s }: { s: IntegrationState }) {
  const { t } = useI18n()
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string>()

  const enable = async () => {
    setBusy(true)
    setError(undefined)
    try {
      await postForm(`/integrations/${s.Name}`, { enabled: 'on' })
      reloadAll()
    } catch (e) {
      setError((e as Error).message)
    } finally {
      setBusy(false)
    }
  }

  return (
    <Alert variant="destructive">
      <TriangleAlert />
      <AlertTitle>{t('%s is disabled').replace('%s', t(s.Title))}</AlertTitle>
      <AlertDescription>
        <p>{t('Disabled automatically after %d failed attempts in a row.').replace('%d', String(s.Failures))}</p>
        {s.LastError ? <p className="break-all">{s.LastError}</p> : null}
        {error ? <p>{error}</p> : null}
        <div className="mt-2 flex items-center gap-3">
          <Button size="sm" variant="outline" disabled={busy} onClick={enable}>
            {t('Enable again')}
          </Button>
          <Link to="/settings" className="text-sm underline underline-offset-4">
            {t('Settings')}
          </Link>
        </div>
      </AlertDescription>
    </Alert>
  )
}

/** One alert per integration the failure threshold switched off. A manual
 *  disable is the user's own choice and gets no alert (see Settings). */
export function IntegrationAlerts({ items }: { items?: IntegrationState[] }) {
  const auto = (items ?? []).filter((s) => s.Disabled && s.Auto)
  if (auto.length === 0) return null
  return (
    <div className="space-y-2">
      {auto.map((s) => (
        <IntegrationAlert key={s.Name} s={s} />
      ))}
    </div>
  )
}
