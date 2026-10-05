import { useEffect, useState } from 'react'
import { toast } from 'sonner'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { SettingsSection as Section } from '@/components/settings-section'
import { useData } from '@/hooks/use-data'
import { api, isAgent } from '@/lib/api'
import { timeAgo, timeUntil } from '@/lib/format'
import { Field } from '@/views/settings-rc'

// 设置页的「终端」一页：闲置多久的终端自动关掉（见 ../../tmux_reap.go）。存在 VPS 上，手机和电脑共用

type Cleanup = { idleHours: number; defaultHours: number }

const CHOICES: [number, string][] = [
  [0, '不自动关'],
  [1, '1 小时'],
  [6, '6 小时'],
  [12, '12 小时'],
  [24, '1 天'],
  [72, '3 天'],
  [168, '7 天'],
  [720, '30 天'],
]

export function TermSettings() {
  const { tmux, refresh } = useData()
  const [cfg, setCfg] = useState<Cleanup>()
  useEffect(() => {
    api<Cleanup>('/api/term/cleanup')
      .then(setCfg)
      .catch((e) => toast.error((e as Error).message))
  }, [])

  async function save(idleHours: number) {
    try {
      setCfg(await api<Cleanup>('/api/term/cleanup', { method: 'POST', body: { idleHours } }))
      refresh() // 各个终端什么时候关跟着变
    } catch (e) {
      toast.error(`没存上：${(e as Error).message}`)
    }
  }

  const terms = tmux.filter((t) => !isAgent(t))
  const closing = terms.filter((t) => t.expiresAt)
  // 手改过 settings.json 的值不在预设里，也列出来
  const choices = cfg && !CHOICES.some(([h]) => h === cfg.idleHours) ? [...CHOICES, [cfg.idleHours, `${cfg.idleHours} 小时`] as [number, string]] : CHOICES

  return (
    <>
      <p className="text-sm text-muted-foreground">
        终端（tmux 会话）开了不关会越攒越多：会话记录页右侧的 shell、接进来看一眼就走的。闲置够久的自动关掉；侧栏和首页上也能随时手动关。
      </p>
      <Section title="自动关闭闲置的终端" desc="只关确实闲着的：没有人连着、只有一个窗格、里面是个什么都没在跑的 shell（或者程序已经退出）。对话（Claude / Codex / Grok）和 Remote Control 不会被自动关。">
        <div className="divide-y rounded-lg border">
          <Field label="闲置多久关掉" hint="既没人操作也没有输出">
            <Select disabled={!cfg} value={cfg ? String(cfg.idleHours) : undefined} onValueChange={(v) => save(Number(v))}>
              <SelectTrigger className="w-full">
                <SelectValue placeholder="…" />
              </SelectTrigger>
              <SelectContent>
                {choices.map(([h, label]) => (
                  <SelectItem key={h} value={String(h)}>
                    {label}
                    {h === cfg?.defaultHours && '（默认）'}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </Field>
        </div>
      </Section>
      {cfg && cfg.idleHours > 0 && (
        <Section title="现在闲着的终端" desc={closing.length ? '到时间自动关掉；在那之前接进去用一下就重新计时。' : undefined}>
          {closing.length === 0 ? (
            <p className="text-sm text-muted-foreground">{terms.length ? `${terms.length} 个终端都在用着，没有闲置的。` : '没有终端。'}</p>
          ) : (
            <div className="divide-y rounded-lg border">
              {closing.map((t) => (
                <div key={t.name} className="flex items-center gap-3 px-3 py-2 text-sm">
                  <span className="min-w-0 flex-1 truncate font-mono text-xs">{t.name}</span>
                  <span className="shrink-0 text-xs text-muted-foreground">
                    {timeAgo(t.lastActive ?? 0)}用过 · {timeUntil(t.expiresAt!)}关闭
                  </span>
                </div>
              ))}
            </div>
          )}
        </Section>
      )}
    </>
  )
}
