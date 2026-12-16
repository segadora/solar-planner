import { useState } from 'react'
import { usePage } from '@/lib/use-page'
import { useAppState } from '@/lib/app-state'
import { useI18n } from '@/lib/i18n'
import { ago, dayTime, timeSec, time, fixed, signed } from '@/lib/format'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Tag, StatusBadge, ErrorNote, Muted, Stat } from '@/components/common'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { TablePageSkeleton } from '@/components/skeletons'
import { BlockLevel } from '@/components/PlannerCard'
import type { LogPageData } from '@/types/api'

const KINDS = ['', 'plan', 'control', 'override', 'guard', 'car', 'ai', 'integration', 'settings', 'mqtt']
const KIND_LABEL: Record<string, string> = {
  '': 'all events',
  ai: 'AI',
  integration: 'integration',
  mqtt: 'MQTT',
}

export default function Log() {
  const [kind, setKind] = useState('')
  const { data, error, loading } = usePage<LogPageData>(`/log${kind ? `?kind=${kind}` : ''}`)
  const { app } = useAppState()
  const { t } = useI18n()

  const guard = app?.Guard
  const car = app?.Car
  const plan = data?.Plan

  if (loading && !data) return <TablePageSkeleton rows={12} cols={5} />

  return (
    <div className="space-y-4">
      <Card>
        <CardHeader className="flex-row items-center justify-between gap-2">
          <div>
            <CardTitle>{t('Planner log')}</CardTitle>
            <Muted>
              {data?.NextRun
                ? `${t('Next plan run')}: ${dayTime(data.NextRun)}`
                : t('What the planner did and will do.')}
            </Muted>
          </div>
          <Select
            value={kind || 'all'}
            onValueChange={(v) => setKind(!v || v === 'all' ? '' : v)}
            items={KINDS.map((k) => ({ value: k || 'all', label: t(KIND_LABEL[k] ?? k) }))}
          >
            <SelectTrigger size="sm" className="w-44">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {KINDS.map((k) => (
                <SelectItem key={k || 'all'} value={k || 'all'}>
                  {t(KIND_LABEL[k] ?? k)}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </CardHeader>
        <CardContent className="space-y-4">
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
            <Stat
              value={guard?.Tripped ? t('TRIPPED') : guard?.Enabled ? t('armed') : t('off')}
              label={t('guard')}
              negative={guard?.Tripped}
            />
            <Stat
              value={car?.Active ? t('charging') : t('idle')}
              label={t('car')}
            />
            <Stat
              value={`${fixed(plan?.Cost, 2)} kr`}
              label={t('current plan')}
              sub={plan ? `${fixed(plan.Hours, 0)} h · ${fixed(plan.SOC, 0)}%` : undefined}
            />
          </div>

          {app?.OverrideActive ? (
            <Muted className="text-yellow-600">
              {t('Override active')}: {t(app.OverrideLabel || '')}
            </Muted>
          ) : null}

          <div>
            <h3 className="mb-1 text-sm font-medium">{t('Expected')}</h3>
            {(data?.Expected ?? []).length ? (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>{t('From')}</TableHead>
                    <TableHead>{t('To')}</TableHead>
                    <TableHead>{t('Mode')}</TableHead>
                    <TableHead>{t('Battery')}</TableHead>
                    <TableHead>{t('Grid net')}</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {data!.Expected!.map((b, i) => (
                    <TableRow key={i}>
                      <TableCell>{dayTime(b.Start)}</TableCell>
                      <TableCell>{time(b.End)}</TableCell>
                      <TableCell>
                        <Tag cls={b.Class}>{t(b.Label)}</Tag>
                      </TableCell>
                      <TableCell className="tabular-nums">
                        <BlockLevel b={b} />
                      </TableCell>
                      <TableCell className="tabular-nums">{signed(b.GridKWh, 1)} kWh</TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            ) : (
              <Muted>{t('No upcoming blocks.')}</Muted>
            )}
          </div>

          <div>
            <h3 className="mb-1 text-sm font-medium">{t('Done')}</h3>
            <ErrorNote>{error || data?.LogError}</ErrorNote>
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t('When')}</TableHead>
                  <TableHead>{t('Kind')}</TableHead>
                  <TableHead>{t('Source')}</TableHead>
                  <TableHead>{t('Action')}</TableHead>
                  <TableHead>{t('Result')}</TableHead>
                  <TableHead>{t('Detail')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {(data?.Events ?? []).map((e) => (
                  <TableRow key={e.ID}>
                    <TableCell className="text-xs">
                      <div>{timeSec(e.At)}</div>
                      <div className="text-muted-foreground">{ago(e.At)}</div>
                    </TableCell>
                    <TableCell>{t(e.Kind)}</TableCell>
                    <TableCell>{t(e.Source)}</TableCell>
                    <TableCell>{t(e.Action)}</TableCell>
                    <TableCell>
                      <StatusBadge kind={e.Result} />
                    </TableCell>
                    <TableCell className="max-w-md whitespace-normal">
                      {t(e.Detail)}
                      {e.Error ? <div className="text-red-500 text-xs">{t(e.Error)}</div> : null}
                    </TableCell>
                  </TableRow>
                ))}
                {(data?.Events ?? []).length === 0 ? (
                  <TableRow>
                    <TableCell colSpan={6}>
                      <Muted>{t('No events yet.')}</Muted>
                    </TableCell>
                  </TableRow>
                ) : null}
              </TableBody>
            </Table>
          </div>
        </CardContent>
      </Card>
    </div>
  )
}
