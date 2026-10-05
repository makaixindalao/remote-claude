import { TriangleAlertIcon } from 'lucide-react'
import type { AgentHealth } from '@/lib/api'
import { timeUntil } from '@/lib/format'
import { cn } from '@/lib/utils'

// codex / grok 的健康状况（../../tmux_agents.go 扫出来的）：模型、上下文和账号限额用了多少，以及要留意的事
// （限额快用完、上下文快满、标着在跑却很久没动静、上一轮出错）。正常时不打扰，只在摘要里写数字

const tone = { ok: '', warn: 'text-(--rc-waiting)', error: 'text-(--rc-error)' }

// 一行摘要：gpt-6-astra high · 上下文 6% · 限额 8%
export function healthSummary(h?: AgentHealth) {
  if (!h) return ''
  return [h.model, h.context ? `上下文 ${h.context}%` : '', h.limit ? `限额 ${h.limit}%` : ''].filter(Boolean).join(' · ')
}

// 悬停时看的全文：摘要 + 一条条原因
export function healthText(h?: AgentHealth) {
  if (!h) return ''
  const resets = h.limit && h.resets ? `限额${timeUntil(h.resets)}重置` : ''
  return [healthSummary(h), resets, ...(h.notes ?? [])].filter(Boolean).join('\n')
}

// 小三角：要留意是琥珀色，出问题是红色；正常不显示
export function HealthMark({ health, className }: { health?: AgentHealth; className?: string }) {
  if (!health || health.level === 'ok') return null
  return (
    <span className={cn('inline-flex shrink-0', tone[health.level], className)} title={(health.notes ?? []).join('\n')} role="img" aria-label={health.level === 'error' ? '出问题了' : '要留意'}>
      <TriangleAlertIcon className="size-3.5" />
    </span>
  )
}

// 终端页页头用的：模型、上下文、限额各一小块，用得多的那项跟着变色；后面跟着原因
export function HealthChips({ health, className }: { health?: AgentHealth; className?: string }) {
  if (!health) return null
  const level = (n: number | undefined, warn: number) => (n && n >= warn ? (n >= 97 ? tone.error : tone.warn) : '')
  return (
    <div className={cn('flex min-w-0 items-center gap-2 text-xs text-muted-foreground', className)} title={healthText(health)}>
      {health.model && <span className="truncate font-mono">{health.model}</span>}
      {!!health.context && <span className={cn('shrink-0 tabular-nums', level(health.context, 85))}>上下文 {health.context}%</span>}
      {!!health.limit && <span className={cn('shrink-0 tabular-nums', level(health.limit, 90))}>限额 {health.limit}%</span>}
      {health.level !== 'ok' && <span className={cn('truncate', tone[health.level])}>{health.notes?.[0]}</span>}
    </div>
  )
}
