import { useState } from 'react'
import { useI18n } from '@/lib/i18n'
import { postForm } from '@/lib/api'
import { reloadAll } from '@/lib/use-page'
import { time } from '@/lib/format'
import { Switch } from '@/components/ui/switch'
import { Muted } from '@/components/common'
import type { IntegrationState } from '@/types/api'

/** The one-line status under an integration's switch. */
export function integrationStatus(s: IntegrationState, t: (k: string) => string): string {
  if (s.Disabled && s.Auto) {
    const why =
      s.Failures === 1
        ? t('Disabled automatically after 1 failed attempt in a row.')
        : t('Disabled automatically after %d failed attempts in a row.').replace('%d', String(s.Failures))
    return s.LastError ? `${why} ${s.LastError}` : why
  }
  if (s.Disabled) return t('Disabled by the user.')
  if (s.Failures > 0) {
    // NextAttempt is only set while the backoff window is open; once it has
    // passed, the next scheduled run simply tries again.
    let line: string
    if (s.NextAttempt) {
      const at = time(s.NextAttempt)
      line =
        s.Failures === 1
          ? t('1 failed attempt in a row, next attempt at %s').replace('%s', at)
          : t('%d failed attempts in a row, next attempt at %s').replace('%d', String(s.Failures)).replace('%s', at)
    } else {
      line =
        s.Failures === 1
          ? t('1 failed attempt in a row')
          : t('%d failed attempts in a row').replace('%d', String(s.Failures))
    }
    return s.LastError ? `${line}: ${s.LastError}` : line
  }
  return ''
}

/** Enabled switch for one integration: the card's action in the header (the
 *  Enabled toggle). Its failure/backoff status belongs in the card body, see
 *  IntegrationStatus; a failed save shows its error next to the toggle. */
export function IntegrationSwitch({ state }: { state?: IntegrationState }) {
  const { t } = useI18n()
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string>()
  if (!state) return null

  const toggle = async (on: boolean) => {
    setBusy(true)
    setError(undefined)
    try {
      await postForm(`/integrations/${state.Name}`, { enabled: on ? 'on' : 'off' })
      reloadAll()
    } catch (e) {
      setError((e as Error).message)
    } finally {
      setBusy(false)
    }
  }

  return (
    <label className="flex items-center gap-2 text-sm font-medium">
      <Switch checked={!state.Disabled} disabled={busy} onCheckedChange={toggle} />
      {t('Enabled')}
      {error ? <span className="text-destructive font-normal">{error}</span> : null}
    </label>
  )
}

/** The one-line failure/backoff status of an integration, shown in the card
 *  body under the header. Nothing when the integration is healthy. */
export function IntegrationStatus({ state }: { state?: IntegrationState }) {
  const { t } = useI18n()
  if (!state) return null
  const status = integrationStatus(state, t)
  if (!status) return null
  return <Muted className="mb-3">{status}</Muted>
}
