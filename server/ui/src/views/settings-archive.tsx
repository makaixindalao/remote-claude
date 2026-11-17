import { useEffect, useState } from 'react'
import { toast } from 'sonner'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { SettingsSection as Section } from '@/components/settings-section'
import { AsleepMark } from '@/components/asleep-mark'
import { StatusDot } from '@/components/state-dot'
import { useData } from '@/hooks/use-data'
import { agentOf } from '@/lib/agents'
import { api, isAgent, type TmuxSession } from '@/lib/api'
import { timeAgo, timeUntil } from '@/lib/format'
import { Field } from '@/views/settings-rc'

// 设置页「对话」一页的最后两块：停着的对话多久没人用就休眠（见 ../../chat_sleep.go）、再多久就自动归档
// （见 ../../chat_archive.go），和现在排着队的是哪几个。存在这台机器上，手机和电脑共用

type ArchiveCfg = { days: number; defaultDays: number }
type SleepCfg = { hours: number; defaultHours: number }

const ARCHIVE_CHOICES: [number, string][] = [
  [0, '不自动归档'],
  [1, '1 天'],
  [3, '3 天'],
  [7, '7 天'],
  [14, '14 天'],
  [30, '30 天'],
]

const SLEEP_CHOICES: [number, string][] = [
  [0, '不休眠'],
  [1, '1 小时'],
  [2, '2 小时'],
  [4, '4 小时'],
  [6, '6 小时'],
  [12, '12 小时'],
  [24, '1 天'],
  [72, '3 天'],
]

// 手改过 settings.json 的值不在预设里，也列出来
function withCurrent(choices: [number, string][], v: number | undefined, label: (v: number) => string) {
  return v === undefined || choices.some(([d]) => d === v) ? choices : [...choices, [v, label(v)] as [number, string]]
}

function Choice({ value, choices, fallback, onChange }: { value?: number; choices: [number, string][]; fallback?: number; onChange: (v: number) => void }) {
  return (
    <Select disabled={value === undefined} value={value === undefined ? undefined : String(value)} onValueChange={(v) => onChange(Number(v))}>
      <SelectTrigger className="w-full">
        <SelectValue placeholder="…" />
      </SelectTrigger>
      <SelectContent>
        {choices.map(([d, label]) => (
          <SelectItem key={d} value={String(d)}>
            {label}
            {d === fallback && '（默认）'}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  )
}

// 一个停着的对话接下来会怎样：睡着的写睡了多久，醒着的写什么时候休眠；再写什么时候归档
function plan(t: TmuxSession) {
  const slept = t.asleep && timeAgo(t.asleep)
  return [
    slept ? (slept === '刚刚' ? '刚休眠' : `${slept}休眠的`) : t.sleepAt && `${timeUntil(t.sleepAt)}休眠`,
    t.archiveAt && `${timeUntil(t.archiveAt)}归档`,
  ]
    .filter(Boolean)
    .join(' · ')
}

export function ArchiveUnusedSetting() {
  const { tmux, refresh } = useData()
  const [archive, setArchive] = useState<ArchiveCfg>()
  const [sleep, setSleep] = useState<SleepCfg>()
  useEffect(() => {
    api<ArchiveCfg>('/api/chat/archive-unused')
      .then(setArchive)
      .catch((e) => toast.error((e as Error).message))
    // 老版本的节点没有这个接口：休眠那一行就一直是灰的，不报错
    api<SleepCfg>('/api/chat/sleep-unused')
      .then(setSleep)
      .catch(() => {})
  }, [])

  async function save<T>(path: string, body: object, set: (v: T) => void) {
    try {
      set(await api<T>(path, { method: 'POST', body }))
      refresh() // 各个对话什么时候休眠、归档跟着变
    } catch (e) {
      toast.error(`没存上：${(e as Error).message}`)
    }
  }

  // 接下来最先发生的在上面：睡着的按归档时间，醒着的按休眠时间
  const next = (t: TmuxSession) => (t.asleep ? t.archiveAt : t.sleepAt || t.archiveAt) ?? Infinity
  const due = tmux.filter((t) => isAgent(t) && t.status && (t.asleep || t.sleepAt || t.archiveAt)).sort((a, b) => next(a) - next(b))
  const on = (archive?.days ?? 0) > 0 || (sleep?.hours ?? 0) > 0

  return (
    <>
      <Section
        title="没人用的对话"
        desc="对话停着（空闲、已完成、出错）没人用，先休眠：结束进程把内存放出来（一个停着的 Claude 也要占三四百 MB），对话照样留在侧栏里，发一句话就按原来的会话、模型和权限模式自动接上。再久一些就照「…」里的「归档对话」那样收起来：会话记录放进项目的「已归档」，取消归档、接着聊都行。在跑的、等你回答的、有终端连着的、有页面开着的都不动。"
      >
        <div className="divide-y rounded-xl border">
          <Field label="多久没用就休眠" hint="接上要几秒钟；侧栏里名称后面挂一弯月亮">
            <Choice
              value={sleep?.hours}
              choices={withCurrent(SLEEP_CHOICES, sleep?.hours, (h) => `${h} 小时`)}
              fallback={sleep?.defaultHours}
              onChange={(hours) => save('/api/chat/sleep-unused', { hours }, setSleep)}
            />
          </Field>
          <Field label="多久没用就归档" hint="没人发话、没打开看过，状态也没变">
            <Choice
              value={archive?.days}
              choices={withCurrent(ARCHIVE_CHOICES, archive?.days, (d) => `${d} 天`)}
              fallback={archive?.defaultDays}
              onChange={(days) => save('/api/chat/archive-unused', { days }, setArchive)}
            />
          </Field>
        </div>
      </Section>
      {on && (
        <Section title="停着的对话" desc={due.length ? '到时间自动休眠、归档；在那之前发一句话、打开看一眼，就重新计时。' : undefined}>
          {due.length === 0 ? (
            <p className="text-sm text-muted-foreground">没有停着没人用的对话。</p>
          ) : (
            <div className="divide-y rounded-xl border">
              {due.map((t) => (
                <div key={t.name} className="flex items-center gap-3 px-4 py-3 text-sm" title={`tmux ${t.name}\n${t.path}`}>
                  <StatusDot status={t.status!} agent={agentOf(t.agent)} />
                  {/* 名称一行、什么时候休眠 / 归档一行：手机上并排放不下 */}
                  <div className="min-w-0 flex-1">
                    <div className="flex items-center gap-1.5">
                      <span className="truncate">{t.title || t.name}</span>
                      {!!t.asleep && <AsleepMark />}
                    </div>
                    <div className="truncate text-xs text-muted-foreground tabular-nums">
                      {timeAgo(t.used ?? 0)}用过 · {plan(t)}
                    </div>
                  </div>
                </div>
              ))}
            </div>
          )}
        </Section>
      )}
    </>
  )
}
