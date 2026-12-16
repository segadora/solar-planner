import { useCallback, useEffect, useRef, useState } from 'react'
import { useI18n } from '@/lib/i18n'
import { useAppState } from '@/lib/app-state'
import { getJSON, postForm } from '@/lib/api'
import { reloadAll } from '@/lib/use-page'
import { dayTime, fixed } from '@/lib/format'
import { Button } from '@/components/ui/button'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Tag, Muted } from '@/components/common'
import { aiModeClass, aiModeLabel } from '@/lib/modes'

type Status = {
  id?: number
  status: string
  provider?: string
  model?: string
  summary?: string
  error?: string
  applied?: boolean
  risks?: string[]
  overrides?: { start: string; end: string; mode: string; charge_rate: number; stop_charge: number; reason: string }[]
  expected_cost_kr?: number
}

export function AIReviewCard() {
  const { t } = useI18n()
  const { app, refresh } = useAppState()
  const [status, setStatus] = useState<Status>()
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState<string>()
  const timer = useRef<ReturnType<typeof setInterval>>(undefined)

  const configured = app?.AIConfigured
  const locked = app?.AIOverrideActive
  const cfg = app?.AIConfig

  const poll = useCallback(() => {
    getJSON<Status>('/planner/review/status')
      .then((s) => {
        setStatus(s)
        if (s.status !== 'running' && timer.current) {
          clearInterval(timer.current)
          timer.current = undefined
          refresh()
        }
      })
      .catch(() => {})
  }, [refresh])

  useEffect(() => {
    poll()
    return () => {
      if (timer.current) clearInterval(timer.current)
    }
  }, [poll])

  const startPolling = () => {
    if (timer.current) clearInterval(timer.current)
    timer.current = setInterval(poll, 2000)
  }

  const review = async () => {
    setBusy(true)
    setErr(undefined)
    try {
      const r = await postForm('/planner/review', {})
      setStatus({ status: 'running', ...(r as object) })
      startPolling()
    } catch (e) {
      setErr((e as Error).message)
    } finally {
      setBusy(false)
    }
  }

  const act = async (path: string, fields: Record<string, string>) => {
    setBusy(true)
    setErr(undefined)
    try {
      await postForm(path, fields)
      refresh()
      reloadAll()
      poll()
    } catch (e) {
      setErr((e as Error).message)
    } finally {
      setBusy(false)
    }
  }

  const s = status
  const showActions = s && (s.status === 'ok' || s.applied)

  return (
    <div className="rounded-lg border bg-card p-4">
      <div className="mb-2 flex items-center justify-between gap-2">
        <h3 className="font-medium">{t('AI review')}</h3>
        <span className="text-muted-foreground text-xs">
          {cfg?.Provider
            ? t('Provider: %s · model %s').replace('%s', cfg.Provider).replace('%s', cfg.Model)
            : t('No AI key configured.')}
        </span>
      </div>

      {err ? <p className="text-destructive mb-2 text-sm">{t(err)}</p> : null}

      {configured ? (
        <Button size="sm" onClick={review} disabled={busy || locked || s?.status === 'running'} title={locked ? t('Control is locked.') : ''}>
          {t('Review plan with AI')}
        </Button>
      ) : (
        <Muted>{t('Add a key under Settings → AI.')}</Muted>
      )}

      {s && s.status === 'running' ? (
        <p className="mt-2 text-sm">
          {t('Reviewing with %s… this can take up to a minute.').replace('%s', s.provider || '')}
        </p>
      ) : null}
      {s && s.status === 'error' ? <p className="text-destructive mt-2 text-sm">{t(s.error || '')}</p> : null}

      {showActions ? (
        <div className="mt-3 space-y-2">
          {s!.summary ? <p className="font-medium">{s!.summary}</p> : null}
          {s!.risks?.length ? (
            <ul className="list-disc pl-5 text-sm">
              {s!.risks.map((r, i) => (
                <li key={i}>{r}</li>
              ))}
            </ul>
          ) : null}
          {s!.overrides?.length ? (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t('From')}</TableHead>
                  <TableHead>{t('To')}</TableHead>
                  <TableHead>{t('Mode')}</TableHead>
                  <TableHead className="text-right">{t('Rate')}</TableHead>
                  <TableHead className="text-right">{t('Stop')}</TableHead>
                  <TableHead>{t('Reason')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {s!.overrides.map((o, i) => (
                  <TableRow key={i}>
                    <TableCell>{dayTime(o.start)}</TableCell>
                    <TableCell>{dayTime(o.end)}</TableCell>
                    <TableCell>
                      <Tag cls={aiModeClass(o)}>{t(aiModeLabel(o))}</Tag>
                    </TableCell>
                    <TableCell className="text-right tabular-nums">{fixed(o.charge_rate, 0)}%</TableCell>
                    <TableCell className="text-right tabular-nums">{fixed(o.stop_charge, 0)}%</TableCell>
                    <TableCell className="whitespace-normal">{o.reason}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          ) : null}

          <div className="flex flex-wrap gap-2">
            {!s!.applied ? (
              <>
                <Button size="sm" disabled={busy || locked} onClick={() => act('/planner/apply-ai', { id: String(s!.id) })}>
                  {t('Use this plan')}
                </Button>
                <Button size="sm" variant="outline" disabled={busy} onClick={() => act('/planner/dismiss-ai', { id: String(s!.id) })}>
                  {t('Dismiss')}
                </Button>
              </>
            ) : app?.AIOverrideActive ? (
              <Button
                size="sm"
                variant="outline"
                disabled={busy}
                onClick={() => {
                  if (confirm(t('Dismiss the AI plan and unlock control?'))) act('/planner/end-ai', {})
                }}
              >
                {t('Dismiss AI plan')}
              </Button>
            ) : (
              <Button size="sm" disabled={busy || locked} onClick={() => act('/planner/apply-ai', { id: String(s!.id) })}>
                {t('Use this plan again')}
              </Button>
            )}
          </div>
        </div>
      ) : null}
    </div>
  )
}
