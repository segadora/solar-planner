// Guards moved from internal/i18n (the Go package was replaced by this
// bundled dictionary and the client translator). They keep the dictionary and
// its sources in sync: every string the UI passes to t(...) must have a Danish
// entry, and every English string produced in Go that the UI shows must be
// covered, so nothing silently falls back to English.
import { readdirSync, readFileSync } from 'node:fs'
import { join, relative, resolve } from 'node:path'
import { describe, expect, it } from 'vitest'
import { da } from './da'
import { Translator, t as translate } from './i18n'

// Vitest runs with web/ as the working directory: web → repo root.
const REPO_ROOT = resolve(process.cwd(), '..')

// unescapeGo resolves the escapes a Go string literal may hold (the match of
// strconv.Unquote for the literals these tests decode).
function unescapeGo(s: string): string {
  return s.replace(/\\(?:x[0-9a-fA-F]{2}|u[0-9a-fA-F]{4}|U[0-9a-fA-F]{8}|[0-7]{3}|.)/g, (m) => {
    const b = m.slice(1)
    if (b.startsWith('x') || b.startsWith('u') || b.startsWith('U')) {
      return String.fromCodePoint(parseInt(b.slice(1), 16))
    }
    if (/^[0-7]{3}$/.test(b)) return String.fromCharCode(parseInt(b, 8))
    switch (b) {
      case 'a': return '\x07'
      case 'b': return '\b'
      case 'f': return '\f'
      case 'n': return '\n'
      case 'r': return '\r'
      case 't': return '\t'
      case 'v': return '\v'
      default: return b // \\ \" \' and anything else map to the character itself
    }
  })
}

function walk(dir: string, fn: (file: string) => void, skip = new Set<string>()) {
  for (const e of readdirSync(dir, { withFileTypes: true })) {
    if (skip.has(e.name)) continue
    const p = join(dir, e.name)
    if (e.isDirectory()) walk(p, fn, skip)
    else fn(p)
  }
}

describe('translations', () => {
  // A fresh translator over the bundled table, independent of the module
  // singleton's language state.
  const tr = new Translator()
  tr.load('da', da)

  it('translates representative UI strings', () => {
    for (const [en, want] of Object.entries({
      'Overview': 'Oversigt',
      'Not in dict': 'Not in dict',
      'Charge until Wed 15:04': 'Oplad til ons 15:04',
      'Load first (until cleared)': 'Forbrug først (indtil annulleret)',
      'Monday': 'mandag',
      '3 min ago': 'for 3 min siden',
      'plan msg · control failed': 'plan msg · styring fejlede',
    })) {
      expect(translate(en)).toBe(want)
    }
  })

  it('translates every t(...) literal in web/src', () => {
    // A t( call that is not the tail of another identifier (set(, format(),
    // followed by a single-quoted, double-quoted or backtick literal.
    const re = /(?:^|[^A-Za-z0-9_$])t\(\s*(?:'((?:[^'\\\n]|\\.)*)'|"((?:[^"\\\n]|\\.)*)"|`((?:[^`\\$]|\\.|\\$[^{])*)`)/g
    const unescapeJS = (s: string) =>
      s.replace(/\\(?:n|.)/g, (m) => (m === '\\n' ? '\n' : m[1]))
    const root = join(REPO_ROOT, 'web', 'src')
    let found = 0
    walk(root, (file) => {
      if (!/\.(ts|tsx)$/.test(file) || file.endsWith('.test.ts') || file.endsWith('.test.tsx')) return
      const src = readFileSync(file, 'utf8')
      for (const m of src.matchAll(re)) {
        const lit = m.slice(1).find((g: string | undefined) => g !== undefined)!
        found++
        const key = unescapeJS(lit)
        // Keys with fmt verbs live in the pattern half of the table, so check
        // the raw map first (as the Go guard did), then the patterns.
        if (!(key in da) && !tr.covers(key)) {
          const line = 1 + src.slice(0, m.index!).split('\n').length - 1
          throw new Error(`${relative(root, file)}:${line}: no Danish for ${JSON.stringify(key)}`)
        }
      }
    })
    expect(found).toBeGreaterThan(0)
  })

  it('translates error strings built in Go', () => {
    // Error strings built with errors.New/fmt.Errorf reach the UI verbatim and
    // the lookup is verbatim. Lowercasing one for ST1005 therefore has to move
    // the da key with it, or the UI falls back to English. The connections
    // save's problems list is appended with plain string literals, so those
    // are matched too.
    const re = /(?:errors\.New|fmt\.Errorf)\(\s*"((?:[^"\\]|\\.)*)"|append\(problems,\s*"((?:[^"\\]|\\.)*)"/g
    const lowerFirst = (s: string) => (s ? s[0].toLowerCase() + s.slice(1) : s)
    const byLowerFirst = new Map(Object.keys(da).map((k) => [lowerFirst(k), k]))
    const skip = new Set(['.git', 'web', 'data', 'bin'])
    walk(REPO_ROOT, (file) => {
      if (!file.endsWith('.go') || file.endsWith('_test.go')) return
      const src = readFileSync(file, 'utf8')
      for (const m of src.matchAll(re)) {
        const lit = unescapeGo(m[1] ?? m[2])
        if (lit in da) continue
        // The connections save's problems strings reach the UI verbatim, so
        // they must have a Danish entry, not just a case-matched one.
        if (m[2] !== undefined) {
          throw new Error(`${relative(REPO_ROOT, file)}: problems string ${JSON.stringify(lit)} has no Danish entry`)
        }
        const key = byLowerFirst.get(lowerFirst(lit))
        if (key) {
          throw new Error(`${relative(REPO_ROOT, file)}: error string ${JSON.stringify(lit)} differs from its Danish key ${JSON.stringify(key)}`)
        }
      }
    }, skip)
  })

  it('translates the recorder card sentences (Go constants)', () => {
    // The recorder card's fixed sentences are Go constants in recorder_api.go
    // (package main), which the two file-scanning guards above don't see: one
    // matches t('literal') in web/src, the other errors.New/fmt.Errorf
    // literals. The literals are deliberately duplicated here; this is the
    // coupling that keeps the card translated. Rewording a constant fails this
    // test until the list and da.ts are updated.
    for (const en of [
      'The recorded data could not be read; the web log has the reason.',
      'The saved recording settings could not be read; the defaults are shown and the web log has the reason.',
    ]) {
      const got = translate(en)
      expect(got, en).not.toBe(en)
      expect(got, en).not.toBe('')
    }
  })

  it('translates the job schedules', () => {
    // The job list's Schedule strings (internal/app/jobs.go) reach the UI via
    // the health endpoint; the guard used to live in internal/app.
    const src = readFileSync(join(REPO_ROOT, 'internal', 'app', 'jobs.go'), 'utf8')
    for (const m of src.matchAll(/Schedule:\s*"((?:[^"\\]|\\.)*)"/g)) {
      const s = unescapeGo(m[1])
      expect(translate(s), s).not.toBe(s)
    }
  })
})
