import { Fragment, useCallback, useEffect, useRef, useState } from 'react'
import { useI18n } from '@/lib/i18n'
import { useAppState } from '@/lib/app-state'
import { getJSON, postForm } from '@/lib/api'
import { reloadAll } from '@/lib/use-page'
import { fixed, signed, dayTime, time } from '@/lib/format'
import { Card, CardAction, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Tag, ErrorNote, Muted } from '@/components/common'
import { aiChargesFromGrid, aiModeClass, aiModeLabel, blockLevel, blockRateText } from '@/lib/modes'
import { PlanWarnings } from '@/components/PlanWarnings'
import { Markdown } from '@/components/Markdown'
import { cn } from '@/lib/utils'
import { toast } from '@/components/ui/toast'
import { CalendarClock, Sparkles } from 'lucide-react'
import type { Block, Plan } from '@/types/api'

type AIStatus = {
  id?: number
  status: string
  provider?: string
  model?: string
  summary?: string
  error?: string
  applied?: boolean
  risks?: string[]
  overrides?: AIOverride[]
  expected_cost_kr?: number
}

type AIOverride = {
  start: string
  end: string
  mode: string
  charge_rate: number
  stop_charge: number
  reason: string
  soc_start?: number
  soc_end?: number
  grid_kwh?: number
}

interface Props {
  plan?: Plan
  blocks: Block[]
  error?: string
}

// Check if two time ranges overlap
function overlaps(aStart: string, aEnd: string, bStart: string, bEnd: string): boolean {
  const as = new Date(aStart).getTime()
  const ae = new Date(aEnd).getTime()
  const bs = new Date(bStart).getTime()
  const be = new Date(bEnd).getTime()
  return as < be && ae > bs
}

// Find AI override that affects a block
function findOverride(block: Block, overrides: AIOverride[]): AIOverride | undefined {
  return overrides.find((o) => overlaps(block.Start, block.End, o.start, o.end))
}

// Battery level a suggestion starts from when the stored review predates the
// server-computed soc_start, so an AI block can still be labelled as a grid
// charge or a hold the same way the plan rows are (see aiModeLabel).
function socAt(plan: Plan | undefined, at: string): number | undefined {
  const t = new Date(at).getTime()
  let soc: number | undefined
  for (const slot of plan?.Slots ?? []) {
    if (new Date(slot.Start).getTime() > t) break
    soc = slot.SOC0
  }
  return soc
}

// A block is replaced when an AI period covers it completely. The server drops
// periods that simulate to the same flows as the plan (a "the plan is fine"
// answer the model sends back as a repeated block), so anything left changes
// something. A period that only covers part of a block does not strike the
// block out: its SOC range and grid number are for the plan's whole block, and
// blanking them would compare two different windows.
function isReplaced(block: Block, overrides: AIOverride[]): boolean {
  const start = new Date(block.Start).getTime()
  const end = new Date(block.End).getTime()
  return overrides.some(
    (o) => new Date(o.start).getTime() <= start && new Date(o.end).getTime() >= end,
  )
}

export function PlannerCard({ plan, blocks, error }: Props) {
  const { t, lang } = useI18n()
  const { app, refresh } = useAppState()
  const [aiStatus, setAiStatus] = useState<AIStatus>()
  const [busy, setBusy] = useState(false)
  const [aiErr, setAiErr] = useState<string>()
  const timer = useRef<ReturnType<typeof setInterval>>(undefined)
  const userReview = useRef(false)

  const configured = app?.AIConfigured
  const locked = app?.AIOverrideActive

  const poll = useCallback(() => {
    getJSON<AIStatus>('/planner/review/status')
      .then((s) => {
        setAiStatus(s)
        if (s.status === 'running') {
          // A scheduled refresh of the applied AI plan runs from cron; keep
          // polling so the card shows it finish.
          if (!timer.current) timer.current = setInterval(poll, 3000)
          return
        }
        if (timer.current) {
          clearInterval(timer.current)
          timer.current = undefined
          refresh()
          reloadAll()
        }
        if (userReview.current && s.status === 'error' && s.error && s.error !== 'AI proposed no changes') {
          toast.add({ type: 'error', description: t(s.error) })
        }
        userReview.current = false
      })
      .catch(() => {})
  }, [refresh, t])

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
    setAiErr(undefined)
    toast.add({ type: 'info', description: t('Generating AI plan…') })
    try {
      const r = await postForm('/planner/review', {})
      userReview.current = true
      setAiStatus({ status: 'running', ...(r as object) })
      startPolling()
    } catch (e) {
      setAiErr((e as Error).message)
      toast.add({ type: 'error', description: t((e as Error).message) })
    } finally {
      setBusy(false)
    }
  }

  const act = async (path: string, fields: Record<string, string>) => {
    setBusy(true)
    setAiErr(undefined)
    try {
      await postForm(path, fields)
      refresh()
      reloadAll()
      poll()
    } catch (e) {
      setAiErr((e as Error).message)
      toast.add({ type: 'error', description: t((e as Error).message) })
    } finally {
      setBusy(false)
    }
  }

  if (!plan && !error) return null

  const s = aiStatus
  // The list covers the whole plan, so every suggested period that is still
  // ahead has its rows on screen before the AI plan can be applied. Periods
  // that have already ended (e.g. a review left over from an earlier day) are
  // dropped, as ValidateAISuggestion does: offering them would only fail.
  const nowMs = Date.now()
  const overrides = (s?.overrides ?? []).filter((o) => new Date(o.end).getTime() > nowMs)
  const showAISuggestion = s && (s.status === 'ok' || s.applied) && overrides.length > 0

  // Build merged rows: original blocks with AI suggestions inline
  const rows: { type: 'block' | 'ai'; block?: Block; override?: AIOverride; replaced?: boolean }[] = []
  
  if (showAISuggestion) {
    // Track which overrides we've shown
    const shownOverrides = new Set<number>()
    
    for (const block of blocks) {
      const override = findOverride(block, overrides)
      const replaced = override ? isReplaced(block, overrides) : false
      
      // Add original block (possibly struck through)
      rows.push({ type: 'block', block, replaced })

      // Show the AI period after the first block it touches, keeping the table
      // in time order; a partly covered block stays unstruck but still gets the
      // suggestion inline.
      if (override) {
        const idx = overrides.indexOf(override)
        if (!shownOverrides.has(idx)) {
          shownOverrides.add(idx)
          rows.push({ type: 'ai', override })
        }
      }
    }
    
    // Add any AI overrides that don't overlap with existing blocks
    overrides.forEach((o, idx) => {
      if (!shownOverrides.has(idx)) {
        rows.push({ type: 'ai', override: o })
      }
    })
  } else {
    // No AI suggestion, just show blocks
    for (const block of blocks) {
      rows.push({ type: 'block', block })
    }
  }

  const showAIReview = aiErr || (s && (s.status === 'running' || s.status === 'error' || showAISuggestion)) || !configured

  // When the plan was made: the stored plan document's creation time.
  const made = plan?.CreatedAt ? new Date(plan.CreatedAt) : undefined
  const madeText = made && !Number.isNaN(made.getTime())
    ? made.toLocaleString(lang === 'da' ? 'da-DK' : 'en-GB', {
        weekday: 'short',
        day: 'numeric',
        month: 'short',
        hour: '2-digit',
        minute: '2-digit',
      })
    : ''

  return (
    <Card>
      <CardHeader>
        <CardTitle className="flex items-center gap-2">
          <CalendarClock className="size-5" />
          {t('Charge planner')}
        </CardTitle>
        {plan ? (
          <Muted>
            {`${t('battery')} ${fixed(plan.Settings.battery_kwh, 0)} kWh · ${t('inverter')} ${fixed(plan.Settings.inverter_kw, 0)} kW · ${fixed(plan.SOC, 0)}%`}
            {!plan.SOCKnown ? ` (${t('assumed')})` : ''}
          </Muted>
        ) : null}
        {plan ? (
          <CardAction className="flex flex-wrap items-center justify-end gap-2">
            {madeText ? <span className="text-xs text-muted-foreground">{t('Plan made')} {madeText}</span> : null}
            {s && s.status === 'error' && configured ? (
              <Button
                size="sm"
                variant="outline"
                onClick={review}
                disabled={busy || locked}
                title={locked ? t('Control is locked.') : ''}
              >
                <Sparkles className="size-4 mr-1" />
                {t('Review again')}
              </Button>
            ) : showAISuggestion ? (
              <>
                {!s!.applied ? (
                  <>
                    <Button size="sm" disabled={busy || locked} onClick={() => act('/planner/apply-ai', { id: String(s!.id) })}>
                      {t('Use AI plan')}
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
                    {t('End AI plan')}
                  </Button>
                ) : (
                  <Button size="sm" disabled={busy || locked} onClick={() => act('/planner/apply-ai', { id: String(s!.id) })}>
                    {t('Use AI plan again')}
                  </Button>
                )}
                {configured && !s?.applied && (
                  <Button size="sm" variant="ghost" onClick={review} disabled={busy || locked || s?.status === 'running'}>
                    {t('Re-review')}
                  </Button>
                )}
              </>
            ) : configured ? (
              <Button
                size="sm"
                variant="outline"
                onClick={review}
                disabled={busy || locked || s?.status === 'running'}
                title={locked ? t('Control is locked.') : ''}
              >
                <Sparkles className="size-4 mr-1" />
                {t('Review with AI')}
              </Button>
            ) : null}
          </CardAction>
        ) : null}
      </CardHeader>
      <CardContent className="space-y-3">
        <ErrorNote>{error}</ErrorNote>
        <PlanWarnings warnings={plan?.Warnings} />
        {plan ? (
          <Muted>
            {t('Estimated cost')} <b>{fixed(plan.Cost, 2)} kr</b> · {t('saves')}{' '}
            <b>{fixed(plan.Saving, 2)} kr</b> ({t('import')} {fixed(plan.ImportKWh, 1)} kWh ·{' '}
            {t('export')} {fixed(plan.ExportKWh, 1)} kWh)
          </Muted>
        ) : null}

        {rows.length ? <h3 className="text-sm font-medium">{t('Battery plan')}</h3> : null}
        {rows.length ? (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t('From')}</TableHead>
                <TableHead>{t('To')}</TableHead>
                <TableHead>{t('Mode')}</TableHead>
                <TableHead className="text-right">{t('Rate')}</TableHead>
                <TableHead>{t('Battery')}</TableHead>
                <TableHead className="text-right">{t('Grid net')}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {rows.map((row, i) => {
                if (row.type === 'block' && row.block) {
                  const b = row.block
                  return (
                    <TableRow key={`block-${i}`} className={cn(row.replaced && 'opacity-50')}>
                      <TableCell className={cn(row.replaced && 'line-through')}>{dayTime(b.Start)}</TableCell>
                      <TableCell className={cn(row.replaced && 'line-through')}>{time(b.End)}</TableCell>
                      <TableCell>
                        <Tag cls={row.replaced ? 'text-muted-foreground' : b.Class}>
                          <span className={cn(row.replaced && 'line-through')}>{t(b.Label)}</span>
                        </Tag>
                      </TableCell>
                      <TableCell className={cn('text-right tabular-nums', row.replaced && 'line-through')}>
                        {blockRateText(b)}
                      </TableCell>
                      <TableCell className={cn('tabular-nums', row.replaced && 'line-through')}>
                        <BlockLevel b={b} />
                      </TableCell>
                      <TableCell className={cn('text-right tabular-nums', row.replaced && 'line-through')}>
                        {signed(b.GridKWh, 1)} kWh
                      </TableCell>
                    </TableRow>
                  )
                } else if (row.type === 'ai' && row.override) {
                  const o = row.override
                  // The server simulates the proposal, so prefer its SOC range
                  // and grid exchange; older stored reviews fall back to the
                  // plan's level at the period start.
                  const soc = o.soc_start ?? socAt(plan, o.start)
                  // Same determination as the tag: a hold keeps the level, so it
                  // has no SOC range to show (stop is not a discharge target).
                  const charging = aiChargesFromGrid(o, soc)
                  const battery =
                    charging === false ? '–'
                    : o.soc_start !== undefined && o.soc_end !== undefined
                      ? `${fixed(o.soc_start, 0)} → ${fixed(o.soc_end, 0)} %`
                    : soc === undefined ? `→ ${fixed(o.stop_charge, 0)} %`
                    : `${fixed(soc, 0)} → ${fixed(o.stop_charge, 0)} %`
                  return (
                    <Fragment key={`ai-${i}`}>
                      <TableRow className="bg-blue-50 dark:bg-blue-950/30 border-b-0">
                        <TableCell>
                          <span className="flex items-center gap-1">
                            <Sparkles className="size-3 text-blue-500" />
                            {dayTime(o.start)}
                          </span>
                        </TableCell>
                        <TableCell>{time(o.end)}</TableCell>
                        <TableCell>
                          <Tag cls={aiModeClass(o, soc)}>{t(aiModeLabel(o, soc))}</Tag>
                        </TableCell>
                        <TableCell className="text-right tabular-nums">
                          {o.mode === 'battery_first' ? `${fixed(o.charge_rate, 0)} %` : '–'}
                        </TableCell>
                        <TableCell className="tabular-nums">{battery}</TableCell>
                        <TableCell className="text-right tabular-nums">
                          {o.grid_kwh === undefined ? '–' : `${signed(o.grid_kwh, 1)} kWh`}
                        </TableCell>
                      </TableRow>
                      <TableRow className="bg-blue-50 dark:bg-blue-950/30">
                        <TableCell colSpan={6} className="pt-0 text-xs text-muted-foreground whitespace-normal">
                          {o.reason}
                        </TableCell>
                      </TableRow>
                    </Fragment>
                  )
                }
                return null
              })}
            </TableBody>
          </Table>
        ) : null}

        {plan?.CarBlocks?.length ? <CarPlan blocks={plan.CarBlocks} /> : null}

        {/* AI Review Section */}
        {showAIReview ? (
          <div className="border-t pt-3 mt-3">
            {aiErr ? <p className="text-destructive mb-2 text-sm">{t(aiErr)}</p> : null}
            {s && s.status === 'running' ? (
              <p className="text-sm text-muted-foreground">
                <Sparkles className="inline size-4 mr-1 animate-pulse" />
                {t('Reviewing with %s…').replace('%s', s.provider || '')}
              </p>
            ) : s && s.status === 'error' ? (
              <p
                className={cn(
                  'text-sm',
                  s.error === 'AI proposed no changes' ? 'text-muted-foreground' : 'text-destructive',
                )}
              >
                {t(s.error || '')}
              </p>
            ) : showAISuggestion ? (
              <div className="space-y-2">
                {s!.summary ? (
                  <div className="flex items-start gap-1 text-sm">
                    <Sparkles className="mt-0.5 size-4 shrink-0 text-blue-500" />
                    <Markdown className="min-w-0">{s!.summary}</Markdown>
                  </div>
                ) : null}
                {s!.risks?.length ? (
                  <ul className="list-disc pl-5 text-sm text-muted-foreground">
                    {s!.risks.map((r, i) => (
                      <li key={i}>
                        <Markdown>{r}</Markdown>
                      </li>
                    ))}
                  </ul>
                ) : null}
              </div>
            ) : (
              <Muted className="text-xs">{t('AI review: add key under Settings → AI')}</Muted>
            )}
          </div>
        ) : null}
      </CardContent>
    </Card>
  )
}

/** The car's own plan: when it charges and how far it gets. */
function CarPlan({ blocks }: { blocks: Block[] }) {
  const { t } = useI18n()
  return (
    <>
      <h3 className="pt-2 text-sm font-medium">{t('Car plan')}</h3>
      <Table aria-label={t('Car plan')}>
        <TableHeader>
          <TableRow>
            <TableHead>{t('From')}</TableHead>
            <TableHead>{t('To')}</TableHead>
            <TableHead className="text-right">{t('Rate')}</TableHead>
            <TableHead>{t('Car')}</TableHead>
            <TableHead className="text-right">{t('Energy')}</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {blocks.map((b) => (
            <TableRow key={b.Start}>
              <TableCell>{dayTime(b.Start)}</TableCell>
              <TableCell>{time(b.End)}</TableCell>
              <TableCell className="text-right tabular-nums">{blockRateText(b)}</TableCell>
              <TableCell className="tabular-nums">
                {b.CarName ? <span className="mr-2 font-medium">{b.CarName}</span> : null}
                {blockLevel(b).text}
              </TableCell>
              <TableCell className="text-right tabular-nums">{fixed(b.GridKWh, 1)} kWh</TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </>
  )
}

/** A plan row's level: the car's in a car block, marked as the car's. */
export function BlockLevel({ b }: { b: Block }) {
  const { t } = useI18n()
  const { text, car } = blockLevel(b)
  return car ? <span title={t("The car's level")}>{t('Car')} {text}</span> : <>{text}</>
}
