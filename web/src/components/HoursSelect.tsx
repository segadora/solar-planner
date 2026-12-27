import { useI18n } from '@/lib/i18n'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'

const HOURS = [12, 24, 48, 72]

export function HoursSelect({ value, onChange }: { value: string; onChange: (v: string) => void }) {
  const { t } = useI18n()
  return (
    <Select
      value={value}
      onValueChange={(v) => v && onChange(v)}
      items={HOURS.map((h) => ({ value: `${h}h`, label: t('Next %d h').replace('%d', String(h)) }))}
    >
      <SelectTrigger size="sm" className="w-36">
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        {HOURS.map((h) => (
          <SelectItem key={h} value={`${h}h`}>
            {t('Next %d h').replace('%d', String(h))}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  )
}
