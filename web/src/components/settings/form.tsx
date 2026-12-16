import { createContext, useContext, useState } from 'react'
import type { ReactNode } from 'react'
import { useForm } from '@tanstack/react-form'
import { useI18n } from '@/lib/i18n'
import { useAppState } from '@/lib/app-state'
import { postForm } from '@/lib/api'
import { reloadAll } from '@/lib/use-page'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Switch } from '@/components/ui/switch'
import { cn } from '@/lib/utils'

// The settings forms run on TanStack Form: one form instance per card owns
// the field state, and each field below renders through the instance's
// Field component. The submit posts the form state as form fields, with the
// same encoding the old uncontrolled inputs produced — the server's
// per-group dispatch (planner.FromForm) keys on which names are present.

type FormValue = string | number | boolean

// What a field's render prop receives (the part of TanStack's FieldApi the
// fields here use; the instance itself is fully typed at its useForm call).
type FieldState = {
  state: { value: FormValue }
  handleBlur: () => void
  handleChange: (v: FormValue) => void
}

// Minimal view of the TanStack form instance the field components share
// through context.
type FormLike = {
  Field: (props: { name: string; children: (field: FieldState) => Promise<ReactNode> | ReactNode }) => ReactNode
}

const FormCtx = createContext<FormLike | null>(null)

function useSettingsForm(): FormLike {
  const f = useContext(FormCtx)
  if (!f) throw new Error('settings fields must be rendered inside a SettingsForm')
  return f
}

// serialize turns the form state into what postForm expects: 'on' for a
// checked checkbox (and nothing for an unchecked one, like FormData does),
// numbers as strings, and empty strings kept so clearing a field clears it
// server-side too.
function serialize(values: Record<string, FormValue>): Record<string, string> {
  const out: Record<string, string> = {}
  for (const [k, v] of Object.entries(values)) {
    if (typeof v === 'boolean') {
      if (v) out[k] = 'on'
    } else if (typeof v === 'number') {
      if (Number.isFinite(v)) out[k] = String(v)
    } else {
      out[k] = v
    }
  }
  return out
}

export function SettingsForm({
  path,
  values,
  children,
  submit,
  disabled,
  note,
  successMsg,
}: {
  path: string
  values: Record<string, FormValue>
  children: ReactNode
  submit: string
  disabled?: boolean
  note?: ReactNode
  successMsg?: string
}) {
  const { t } = useI18n()
  const { refresh } = useAppState()
  const [busy, setBusy] = useState(false)
  const [result, setResult] = useState<{ ok?: boolean; error?: string; problems?: string[] }>()

  const form = useForm({
    defaultValues: values,
    onSubmit: async ({ value }) => {
      setBusy(true)
      setResult(undefined)
      try {
        const r = await postForm(path, serialize(value))
        setResult(r)
        refresh()
        reloadAll()
      } catch (err) {
        setResult({ error: (err as Error).message })
      } finally {
        setBusy(false)
      }
    },
  })

  return (
    // The cast is the price of TanStack's very wide Field props type; the
    // fields only call it with name and children.
    <FormCtx.Provider value={form as unknown as FormLike}>
      <form
        onSubmit={(e) => {
          e.preventDefault()
          form.handleSubmit()
        }}
        className="space-y-3"
        autoComplete="off"
      >
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">{children}</div>
        {note}
        <div className="flex items-center gap-3">
          <Button type="submit" disabled={busy || disabled}>
            {submit}
          </Button>
          {result?.ok && !result.problems?.length ? (
            <span className="text-emerald-600 text-sm">{t(successMsg ?? 'Saved')}</span>
          ) : null}
          {result?.error ? <span className="text-destructive text-sm">{t(result.error)}</span> : null}
          {result?.problems?.length ? (
            <span className="text-yellow-600 text-sm">{result.problems.map((p) => t(p)).join(' · ')}</span>
          ) : null}
        </div>
      </form>
    </FormCtx.Provider>
  )
}

// ---- fields ----

export function NumberField({
  name,
  label,
  unit,
  step,
  min,
  max,
  full,
}: {
  name: string
  label: string
  unit?: string
  step?: string | number
  min?: string | number
  max?: string | number
  full?: boolean
}) {
  const form = useSettingsForm()
  const { t } = useI18n()
  return (
    <form.Field name={name}>
      {(field) => (
        <div className={cn('space-y-1', full && 'sm:col-span-2')}>
          <Label htmlFor={name}>{t(label)}</Label>
          {unit ? (
            // The unit sits at the right end of the input; the wrapper
            // carries the border and focus ring so it takes the width it
            // needs.
            <div className="border-input flex h-8 w-full items-center rounded-md border bg-transparent shadow-xs transition-[color,box-shadow] focus-within:border-ring focus-within:ring-ring/50 focus-within:ring-[3px]">
              <Input
                id={name}
                name={name}
                type="number"
                step={step}
                min={min}
                max={max}
                value={String(field.state.value ?? '')}
                onBlur={field.handleBlur}
                onChange={(e) => field.handleChange(e.target.value === '' ? '' : Number(e.target.value))}
                className="h-full w-full rounded-none border-0 bg-transparent shadow-none focus-visible:ring-0 dark:bg-transparent"
              />
              <span className="pr-2.5 text-xs text-muted-foreground">{unit}</span>
            </div>
          ) : (
            <Input
              id={name}
              name={name}
              type="number"
              step={step}
              min={min}
              max={max}
              value={String(field.state.value ?? '')}
              onBlur={field.handleBlur}
              onChange={(e) => field.handleChange(e.target.value === '' ? '' : Number(e.target.value))}
            />
          )}
        </div>
      )}
    </form.Field>
  )
}

export function TextField({
  name,
  label,
  type = 'text',
  placeholder,
  autoComplete,
  spellCheck,
  inputMode,
  full,
}: {
  name: string
  label: string
  type?: string
  placeholder?: string
  autoComplete?: string
  spellCheck?: boolean
  inputMode?: 'numeric' | 'decimal' | 'email' | 'url'
  full?: boolean
}) {
  const form = useSettingsForm()
  const { t } = useI18n()
  return (
    <form.Field name={name}>
      {(field) => (
        <div className={cn('space-y-1', full && 'sm:col-span-2')}>
          <Label htmlFor={name}>{t(label)}</Label>
          <Input
            id={name}
            name={name}
            type={type}
            placeholder={placeholder}
            autoComplete={autoComplete}
            spellCheck={spellCheck}
            inputMode={inputMode}
            value={String(field.state.value ?? '')}
            onBlur={field.handleBlur}
            onChange={(e) => field.handleChange(e.target.value)}
          />
        </div>
      )}
    </form.Field>
  )
}

// SecretField is for API keys and passwords: plain text on purpose, so the
// saved value can be read and checked.
export function SecretField({ name, label, full, placeholder }: { name: string; label: string; full?: boolean; placeholder?: string }) {
  return <TextField name={name} label={label} type="text" autoComplete="off" spellCheck={false} full={full} placeholder={placeholder} />
}

// SelectField is a native select styled like the shadcn inputs: the options
// belong to the field (unlike a popover), which keeps it small and touch
// friendly on the settings page.
export function SelectField({
  name,
  label,
  options,
  onValueChange,
  full,
}: {
  name: string
  label: string
  options: { value: string; label: string }[]
  onValueChange?: (v: string) => void
  full?: boolean
}) {
  const form = useSettingsForm()
  const { t } = useI18n()
  return (
    <form.Field name={name}>
      {(field) => (
        <div className={cn('space-y-1', full && 'sm:col-span-2')}>
          <Label htmlFor={name}>{t(label)}</Label>
          <select
            id={name}
            name={name}
            className="border-input flex h-8 w-full items-center justify-between rounded-md border bg-transparent px-2.5 py-1 text-xs shadow-xs outline-none transition-colors focus-visible:border-ring focus-visible:ring-1 focus-visible:ring-ring/50 disabled:cursor-not-allowed disabled:bg-input/50 disabled:opacity-50 dark:bg-input/30"
            value={String(field.state.value ?? '')}
            onBlur={field.handleBlur}
            onChange={(e) => {
              field.handleChange(e.target.value)
              onValueChange?.(e.target.value)
            }}
          >
            {options.map((o) => (
              <option key={o.value} value={o.value}>
                {o.label}
              </option>
            ))}
          </select>
        </div>
      )}
    </form.Field>
  )
}

export function CheckField({ name, label }: { name: string; label: string }) {
  const form = useSettingsForm()
  const { t } = useI18n()
  return (
    <form.Field name={name}>
      {(field) => (
        <label htmlFor={name} className="flex items-center gap-2 text-sm sm:col-span-2">
          <Switch
            id={name}
            name={name}
            checked={!!field.state.value}
            onCheckedChange={(checked) => field.handleChange(!!checked)}
          />
          {t(label)}
        </label>
      )}
    </form.Field>
  )
}

// ---- standalone primitives (no form context) ----
// Used by forms that manage their own state, e.g. the import page; they are
// the same shadcn inputs the settings fields render.

export function Field({ label, children, full }: { label: string; children: ReactNode; full?: boolean }) {
  const { t } = useI18n()
  return (
    <div className={cn('space-y-1', full && 'sm:col-span-2')}>
      <Label>{t(label)}</Label>
      {children}
    </div>
  )
}

export function TextInput(props: React.InputHTMLAttributes<HTMLInputElement>) {
  return <Input {...props} />
}

export function PasswordInput(props: React.InputHTMLAttributes<HTMLInputElement>) {
  return <Input type="password" autoComplete="new-password" {...props} />
}

export function NativeSelect(props: React.SelectHTMLAttributes<HTMLSelectElement>) {
  return (
    <select
      className="border-input flex h-8 w-full items-center justify-between rounded-md border bg-transparent px-2.5 py-1 text-xs shadow-xs outline-none transition-colors focus-visible:border-ring focus-visible:ring-1 focus-visible:ring-ring/50 disabled:cursor-not-allowed disabled:bg-input/50 disabled:opacity-50 dark:bg-input/30"
      {...props}
    />
  )
}
