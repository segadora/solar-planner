import { createContext, useCallback, useContext, useMemo, useState } from 'react'
import type { ReactNode } from 'react'
import { da } from './da'

// Client port of the former Go i18n engine. English is the source language and
// strings are keyed by their English text; the Danish table is bundled here, so
// messages produced in Go translate at display time with the same dictionary.

const TOK = /%%|%[-+# 0]*(?:\d+|\*)?(?:\.\d+)?[vdsfgqxXwTt]/g

type Split = { parts: string[]; verbs: string[] }

function split(f: string): Split {
  const parts: string[] = ['']
  const verbs: string[] = []
  let last = 0
  for (const m of f.matchAll(TOK)) {
    const i = m.index!
    parts[parts.length - 1] += f.slice(last, i)
    if (m[0] === '%%') {
      parts[parts.length - 1] += '%'
    } else {
      parts.push('')
      verbs.push(m[0][m[0].length - 1])
    }
    last = i + m[0].length
  }
  parts[parts.length - 1] += f.slice(last)
  return { parts, verbs }
}

function capture(verb: string): string {
  if ('dfgxX'.includes(verb)) return '([-+]?[0-9][0-9.,]*|[-+]?Inf|NaN)'
  return '(.+?)'
}

function quoteMeta(s: string): string {
  return s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
}

type Pattern = { re: RegExp; out: string[]; lit: number; rank: number }

function patternRank(en: string, parts: string[]): number {
  if (en === '%s: %s') return 3
  if (en === '%s · %s' || en === '%s, %s' || en === '%s; %s') return 1
  if (parts[0] === '') return 2
  return 0
}

const DA_WEEK: Record<string, string> = {
  Monday: 'mandag', Tuesday: 'tirsdag', Wednesday: 'onsdag', Thursday: 'torsdag',
  Friday: 'fredag', Saturday: 'lørdag', Sunday: 'søndag',
  Mon: 'man', Tue: 'tir', Wed: 'ons', Thu: 'tor', Fri: 'fre', Sat: 'lør', Sun: 'søn',
}
const DA_MONTH: Record<string, string> = {
  January: 'januar', February: 'februar', March: 'marts', April: 'april', May: 'maj',
  June: 'juni', July: 'juli', August: 'august', September: 'september', October: 'oktober',
  November: 'november', December: 'december',
  Jan: 'jan', Feb: 'feb', Mar: 'mar', Apr: 'apr', Jun: 'jun', Jul: 'jul', Aug: 'aug',
  Sep: 'sep', Oct: 'okt', Nov: 'nov', Dec: 'dec',
}
const NAME_RE = new RegExp(
  '\\b(' + [...Object.keys(DA_WEEK), ...Object.keys(DA_MONTH)].join('|') + ')\\b',
  'g',
)

function daNames(s: string): string {
  return s.replace(NAME_RE, (m) => DA_WEEK[m] ?? DA_MONTH[m] ?? m)
}

export class Translator {
  private exact: Record<string, string> = {}
  private patterns: Pattern[] = []
  lang = 'en'

  load(lang: string, dict: Record<string, string>) {
    this.lang = lang
    this.exact = {}
    this.patterns = []
    for (const [en, da] of Object.entries(dict)) {
      const { parts, verbs } = split(en)
      if (parts.length === 1) {
        this.exact[en] = da
        continue
      }
      let expr = '^'
      let lit = 0
      parts.forEach((p, i) => {
        if (i > 0) expr += capture(verbs[i - 1])
        expr += quoteMeta(p)
        lit += p.length
      })
      expr += '$'
      const out = split(da).parts
      if (out.length !== parts.length) continue // mismatched verbs: skip
      this.patterns.push({ re: new RegExp(expr, 's'), out, lit, rank: patternRank(en, parts) })
    }
    this.patterns.sort((a, b) => (a.rank !== b.rank ? a.rank - b.rank : b.lit - a.lit))
  }

  /** covers reports whether s would be translated: an exact key, or a match
   *  for one of the fmt-verb patterns (what a Go message looks like). */
  covers(s: string): boolean {
    return s in this.exact || this.patterns.some((p) => p.re.test(s))
  }

  t(s: string): string {
    if (this.lang !== 'da' || !s) return s
    const hit = this.exact[s]
    if (hit !== undefined) return hit
    for (const p of this.patterns) {
      const m = s.match(p.re)
      if (!m) continue
      let res = ''
      p.out.forEach((part, i) => {
        res += part
        if (i < p.out.length - 1) res += this.t(m[i + 1])
      })
      return res
    }
    return daNames(s)
  }
}

const translator = new Translator()
// Danish is the default; the provider switches to English when the user has
// picked it. The bundled table needs no fetch, so it is loaded once here.
translator.load('da', da)

/** Module-level translate, usable outside React (e.g. chart helpers). */
export function t(s: string): string {
  return translator.t(s)
}

export function currentLang(): string {
  return translator.lang
}

type Lang = 'en' | 'da'
type Ctx = { lang: Lang; setLang: (l: string) => void; t: (s: string) => string }
const I18nContext = createContext<Ctx>({ lang: 'en', setLang: () => {}, t: (s) => s })

function detectLang(): Lang {
  try {
    const saved = localStorage.getItem('lang')
    if (saved === 'en' || saved === 'da') return saved
  } catch {
    // storage unavailable: use the default
  }
  // Danish is the default; English only when the user picks it.
  return 'da'
}

// applyLang puts a language's table in the translator. It is synchronous, so
// it runs in the state initializer too: the very first paint already has the
// right language, with no gating and no English flash.
function applyLang(l: Lang) {
  translator.load(l, l === 'da' ? da : {})
  document.documentElement.lang = l
}

export function I18nProvider({ children }: { children: ReactNode }) {
  const [lang, setLangState] = useState<Lang>(() => {
    const l = detectLang()
    applyLang(l)
    return l
  })

  const setLang = useCallback((l: string) => {
    const next: Lang = l === 'da' ? 'da' : 'en'
    try {
      localStorage.setItem('lang', next)
    } catch {
      // not persisted; the choice still applies to this session
    }
    // The table is bundled, so the switch is immediate and never unmounts
    // the app or drops its state.
    applyLang(next)
    setLangState(next)
  }, [])

  const value = useMemo<Ctx>(
    () => ({ lang, setLang, t: (s: string) => translator.t(s) }),
    [lang, setLang],
  )
  return <I18nContext.Provider value={value}>{children}</I18nContext.Provider>
}

export function useI18n() {
  return useContext(I18nContext)
}
