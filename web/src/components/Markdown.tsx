import { useMemo } from 'react'

interface Props {
  children: string
  className?: string
}

// Small markdown renderer for chat bubbles. Everything is HTML-escaped first,
// so model output can never inject markup. Supports:
//   # headings, **bold**, *italic*, ~~strike~~, `code`, ```fences```,
//   - bullets, 1. numbered lists, > quotes, --- rules and [links](url).
export function Markdown({ children, className }: Props) {
  const html = useMemo(() => renderMarkdown(children), [children])
  return <div className={className} dangerouslySetInnerHTML={{ __html: html }} />
}

function escapeHtml(text: string): string {
  return text
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#039;')
}

const CODE_BLOCK =
  '<pre class="my-2 p-2 bg-black/10 dark:bg-white/10 rounded text-xs overflow-x-auto"><code>$1</code></pre>'

function renderMarkdown(text: string): string {
  // Code fences first: their contents must never be parsed as markdown.
  return text
    .split(/(```[\s\S]*?```)/g)
    .map((part) => {
      if (part.startsWith('```') && part.endsWith('```') && part.length >= 6) {
        const body = part.slice(3, -3).replace(/^\n+|\n+$/g, '')
        // Drop an optional language identifier on the first line.
        const lines = body.split('\n')
        const code = /^[a-z0-9+#-]+$/i.test(lines[0].trim()) ? lines.slice(1).join('\n') : body
        return CODE_BLOCK.replace('$1', escapeHtml(code.trim()))
      }
      return renderBlocks(part)
    })
    .join('')
}

function renderBlocks(text: string): string {
  const lines = text.split('\n')
  let out = ''
  let list: 'ul' | 'ol' | null = null
  let quote = false

  const closeList = () => {
    if (list) {
      out += `</${list}>`
      list = null
    }
  }
  const closeQuote = () => {
    if (quote) {
      out += '</blockquote>'
      quote = false
    }
  }
  const openList = (kind: 'ul' | 'ol') => {
    closeQuote()
    if (list !== kind) {
      closeList()
      out += `<${kind} class="${kind === 'ul' ? 'list-disc' : 'list-decimal'} pl-4 my-1 space-y-0.5">`
      list = kind
    }
  }

  for (const raw of lines) {
    const line = raw.replace(/\s+$/, '')

    if (!line.trim()) {
      closeList()
      closeQuote()
      continue
    }

    // Horizontal rule
    if (/^\s*([-*_])\1{2,}\s*$/.test(line)) {
      closeList()
      closeQuote()
      out += '<hr class="my-2 border-border"/>'
      continue
    }

    // Headings
    const heading = line.match(/^(#{1,6})\s+(.+)$/)
    if (heading) {
      closeList()
      closeQuote()
      const level = heading[1].length
      const size = ['text-base', 'text-base', 'text-sm', 'text-sm', 'text-sm', 'text-sm'][level - 1]
      out += `<p class="font-semibold ${size} mt-2 mb-1">${processInline(heading[2])}</p>`
      continue
    }

    // Blockquote
    const quoted = line.match(/^>\s?(.*)$/)
    if (quoted) {
      closeList()
      if (!quote) {
        out += '<blockquote class="border-l-2 border-border pl-2 my-1 text-muted-foreground">'
        quote = true
      }
      out += `<div>${processInline(quoted[1])}</div>`
      continue
    }
    closeQuote()

    // Bullets
    const bullet = line.match(/^\s*[-*+]\s+(.+)$/)
    if (bullet) {
      openList('ul')
      out += `<li>${processInline(bullet[1])}</li>`
      continue
    }

    // Numbered items
    const numbered = line.match(/^\s*\d+[.)]\s+(.+)$/)
    if (numbered) {
      openList('ol')
      out += `<li>${processInline(numbered[1])}</li>`
      continue
    }

    // Plain line
    closeList()
    out += `<div>${processInline(line)}</div>`
  }

  closeList()
  closeQuote()
  return out
}

function safeHref(url: string): string {
  const u = url.trim()
  if (/^(https?:|mailto:|\/)/i.test(u)) return u
  return '#'
}

function processInline(text: string): string {
  let out = escapeHtml(text)

  // Inline code first, so its contents are not formatted further.
  out = out.replace(
    /`([^`]+)`/g,
    '<code class="px-1 py-0.5 bg-black/10 dark:bg-white/10 rounded text-xs">$1</code>',
  )

  // Bold, then italic, then strikethrough.
  out = out.replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>')
  out = out.replace(/__([^_]+)__/g, '<strong>$1</strong>')
  out = out.replace(/(^|[^*])\*([^*\s][^*]*)\*/g, '$1<em>$2</em>')
  // Underscore emphasis only at word boundaries, so identifiers such as
  // total/battery_state_of_charge stay intact.
  out = out.replace(/(^|\W)_([^_]+)_(?=\W|$)/g, '$1<em>$2</em>')
  out = out.replace(/~~([^~]+)~~/g, '<del>$1</del>')

  // Links (href scheme restricted).
  out = out.replace(
    /\[([^\]]+)\]\(([^)\s]+)\)/g,
    (_m, label: string, url: string) =>
      `<a href="${safeHref(url)}" target="_blank" rel="noopener noreferrer" class="text-primary underline">${label}</a>`,
  )

  return out
}
