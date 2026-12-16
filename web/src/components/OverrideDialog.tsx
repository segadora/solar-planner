import { useState } from 'react'
import { useAppState } from '@/lib/app-state'
import { useI18n } from '@/lib/i18n'
import { postForm } from '@/lib/api'
import { reloadAll } from '@/lib/use-page'
import { dayTime } from '@/lib/format'
import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from '@/components/ui/dialog'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { Lock, SlidersHorizontal } from 'lucide-react'

// OverrideDialog sets a manual inverter mode for a limited time. It is opened
// from the charge plan card instead of always occupying the sidebar.
export function OverrideDialog() {
  const { app, refresh } = useAppState()
  const { t } = useI18n()
  const [open, setOpen] = useState(false)
  const [mode, setMode] = useState('')
  const [duration, setDuration] = useState('2h')
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState<string>()

  if (!app?.PlannerEnabled) return null

  const active = app.OverrideActive
  const aiLocked = app.AIOverrideActive
  const gridFirst = app.Control?.grid_first_enabled

  const act = async (fn: () => Promise<unknown>) => {
    setBusy(true)
    setErr(undefined)
    try {
      await fn()
      refresh()
      reloadAll()
      setOpen(false)
    } catch (e) {
      setErr((e as Error).message)
    } finally {
      setBusy(false)
    }
  }

  const modeItems = [
    { value: 'charge', label: t('Charge') },
    { value: 'hold', label: t('Hold battery') },
    { value: 'load_first', label: t('Load first') },
    ...(gridFirst ? [{ value: 'grid_first', label: t('Grid first') }] : []),
  ]
  const durationItems = [
    { value: '30m', label: '30 min' },
    { value: '1h', label: `1 ${t('h')}` },
    { value: '2h', label: `2 ${t('h')}` },
    { value: '4h', label: `4 ${t('h')}` },
    { value: 'until_cleared', label: t('until cleared') },
  ]

  return (
    <Dialog open={open} onOpenChange={setOpen}>
      <DialogTrigger
        render={
          <Button
            size="sm"
            variant={active ? 'secondary' : 'outline'}
            className="relative gap-1.5"
            title={t('Manual override')}
          />
        }
      >
        <SlidersHorizontal className="size-4" />
        <span className="hidden sm:inline">{t('Override')}</span>
        {active ? (
          <span
            className="bg-primary absolute -top-1 -right-1 size-2 rounded-full"
            aria-label={t('Override active')}
          />
        ) : null}
      </DialogTrigger>

      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{t('Manual override')}</DialogTitle>
          <DialogDescription>
            {t('Set a mode for a limited time; the plan resumes afterwards.')}
          </DialogDescription>
        </DialogHeader>

        {err ? <p className="text-destructive text-sm">{t(err)}</p> : null}

        {aiLocked ? (
          <div className="space-y-2">
            <p className="text-muted-foreground flex items-start gap-1 text-sm">
              <Lock className="mt-0.5 size-4 shrink-0" />
              {t('AI plan running until %s. Control is locked.').replace(
                '%s',
                dayTime(app.Override?.until),
              )}
            </p>
            <Button
              size="sm"
              variant="outline"
              className="w-full"
              disabled={busy}
              onClick={() => {
                if (confirm(t('Dismiss the AI plan and unlock control?')))
                  act(() => postForm('/planner/end-ai', {}))
              }}
            >
              {t('Dismiss AI plan')}
            </Button>
          </div>
        ) : (
          <div className="space-y-3">
            <div className="space-y-1">
              <Label>{t('Manual mode')}</Label>
              <Select
                value={mode || null}
                onValueChange={(v) => setMode(v ?? '')}
                items={modeItems}
              >
                <SelectTrigger className="w-full">
                  <SelectValue placeholder={t('Choose mode…')} />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="charge">{t('Charge')}</SelectItem>
                  <SelectItem value="hold">{t('Hold battery')}</SelectItem>
                  <SelectItem value="load_first">{t('Load first')}</SelectItem>
                  {gridFirst ? <SelectItem value="grid_first">{t('Grid first')}</SelectItem> : null}
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-1">
              <Label>{t('Override duration')}</Label>
              <Select
                value={duration}
                onValueChange={(v) => v && setDuration(v)}
                items={durationItems}
              >
                <SelectTrigger className="w-full">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="30m">30 min</SelectItem>
                  <SelectItem value="1h">1 {t('h')}</SelectItem>
                  <SelectItem value="2h">2 {t('h')}</SelectItem>
                  <SelectItem value="4h">4 {t('h')}</SelectItem>
                  <SelectItem value="until_cleared">{t('until cleared')}</SelectItem>
                </SelectContent>
              </Select>
            </div>
            <Button
              size="sm"
              className="w-full"
              disabled={busy || !mode}
              onClick={() => act(() => postForm('/control/override', { mode, duration }))}
            >
              {t('Apply override')}
            </Button>

            {active ? (
              <div className="space-y-2 border-t pt-3">
                <p className="text-muted-foreground text-sm">
                  {t('Active:')} {t(app.OverrideLabel || '')}
                </p>
                <Button
                  size="sm"
                  variant="secondary"
                  className="w-full"
                  disabled={busy}
                  onClick={() => act(() => postForm('/control/release', {}))}
                >
                  {t('Release / Auto')}
                </Button>
              </div>
            ) : null}
          </div>
        )}

        {app.Control ? (
          <p className="text-muted-foreground text-xs">
            {app.Control.auto_control ? t('Auto: on') : t('Auto: off')}
          </p>
        ) : null}
      </DialogContent>
    </Dialog>
  )
}
