import { useCallback, useEffect, useState, type ReactNode } from 'react'
import { RefreshCwIcon, TriangleAlertIcon } from 'lucide-react'
import { toast } from 'sonner'
import { AgentMark } from '@/components/agent-mark'
import { Button } from '@/components/ui/button'
import { Select, SelectContent, SelectItem, SelectSeparator, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Switch } from '@/components/ui/switch'
import { effectiveEffort, modeText, optionHint } from '@/components/composer'
import { MoreModelsItem, useModelSelect } from '@/components/model-options'
import { SettingsSection as Section } from '@/components/settings-section'
import { useCatalog } from '@/hooks/use-catalog'
import { useData } from '@/hooks/use-data'
import { agentLabel, agentModes, dangerMode, hasChat, modeHint, type Agent } from '@/lib/agents'
import { api, type AgentsConfigResp, type AgentStatusEntry, type Catalog, type ChatChoice, type ChatPrefs } from '@/lib/api'
import { modelName, optionName, sameModel } from '@/lib/models'
import { EFFORT_BY_MODEL, newChatSettings, saveDefaults, useChatPrefs, type Settings } from '@/lib/prefs'
import { cn } from '@/lib/utils'
import { ArchiveUnusedSetting } from '@/views/settings-archive'
import { Field } from '@/views/settings-rc'

// 设置页的「对话」一页：支持的智能体开关（决定哪些已安装的 CLI 出现在新对话 / 工作流 / 默认设置中）、
// 各支持网页对话的 CLI 默认模型 / effort / 权限模式、超时自动同意与自动归档。都存在 VPS 上（见 ../../prefs.go、../../agents.go）

const LAST = '__last__' // Select 的选项值不能是空串，「和上次一致」用它代替
// 触发器上显示的不是选中项的原文（「和上次一致 · Opus 5.5」这种），自己写一段；但还得套在 SelectValue 里 ——
// 下拉面板默认按选中项对齐触发器（components/ui/select.tsx 的 item-aligned），Radix 要量 SelectValue 的位置才摆得出来，
// 少了它整个面板会飘到页面外面，点开像没反应（composer.tsx 那些用的是 popper，不用量）
const CLAUDE_EFFORTS = ['low', 'medium', 'high', 'xhigh', 'max']

const AGENT_DESC: Record<Agent, string> = {
  claude: '原生 stream-json 对话、工作流与终端',
  codex: '原生 app-server 对话、工作流与终端',
  grok: '仅限终端使用（无网页对话）',
  agy: '原生 ACP 对话与工作流',
  omp: '网页对话与原生 RPC 工作流',
  opencode: '原生 ACP 对话与工作流',
  dsh: 'DeepSeek Harness（dsh-tui），原生 ACP 对话与工作流',
}

const TRANSPORT_BADGE: Partial<Record<AgentStatusEntry['transport'], string>> = {
  acp: 'ACP',
  stream: 'stream-json',
  'app-server': 'app-server',
}

export function ChatSettings() {
  const prefs = useChatPrefs()
  const { agents } = useData()
  const chatAgents: Agent[] = ['claude', ...agents.filter((a) => a !== 'claude' && hasChat(a))]
  return (
    <>
      <SupportedAgentsSetting />
      <div className="space-y-1 border-t pt-8">
        <h2 className="text-sm font-medium">新对话默认参数</h2>
        <p className="text-xs text-muted-foreground">
          以下仅列出已启用且支持网页对话的智能体。每一项都可以选「和上次一致」：跟着上次在输入框里选的走，开始以后在输入框下面照样能换。
        </p>
      </div>
      {chatAgents.map((a) => (
        <AgentDefaults key={a} agent={a} prefs={prefs?.[a]} loaded={!!prefs} />
      ))}
      <AutoApproveSetting agents={chatAgents} />
      <ArchiveUnusedSetting />
    </>
  )
}

function SupportedAgentsSetting() {
  const { setAvailableAgents } = useData()
  const [items, setItems] = useState<AgentStatusEntry[] | null>(null)
  const [error, setError] = useState('')
  const [refreshing, setRefreshing] = useState(false)
  const [saving, setSaving] = useState<Agent | ''>('')

  const load = useCallback(
    async (manual = false) => {
      if (manual) setRefreshing(true)
      try {
        const res = await api<AgentsConfigResp>('/api/agents')
        setItems(res.agents)
        setError('')
        if (res.available?.length) setAvailableAgents(res.available)
      } catch (e) {
        const msg = (e as Error).message
        if (manual) toast.error(`检测失败：${msg}`)
        else setError(msg)
      } finally {
        if (manual) setRefreshing(false)
      }
    },
    [setAvailableAgents],
  )

  useEffect(() => {
    void load()
  }, [load])

  async function toggle(item: AgentStatusEntry, enabled: boolean) {
    if (!item.installed || item.locked || saving) return
    const prev = items
    setSaving(item.id)
    setItems((cur) => cur?.map((x) => (x.id === item.id ? { ...x, enabled } : x)) ?? null)
    try {
      const res = await api<AgentsConfigResp>('/api/agents', { method: 'POST', body: { agent: item.id, enabled } })
      setItems(res.agents)
      if (res.available?.length) setAvailableAgents(res.available)
    } catch (e) {
      setItems(prev)
      toast.error(`没存上：${(e as Error).message}`)
    } finally {
      setSaving('')
    }
  }

  const installedCount = items ? items.filter((a) => a.installed).length : 0
  const enabledCount = items ? items.filter((a) => a.installed && a.enabled).length : 0

  return (
    <Section
      title="支持的智能体"
      desc="控制这台机器上哪些已安装的 CLI 显示在新对话、工作流和下方默认设置中。关闭不会删除历史会话，也不中断正在运行的对话。"
      action={
        items && (
          <div className="flex items-center gap-2">
            <span className="text-xs tabular-nums text-muted-foreground">
              已启用 {enabledCount} / {installedCount}
            </span>
            <Button
              size="sm"
              variant="ghost"
              className="h-7 gap-1.5 px-2 text-xs text-muted-foreground hover:text-foreground"
              disabled={refreshing}
              onClick={() => void load(true)}
            >
              <RefreshCwIcon className={cn('size-3.5', refreshing && 'animate-spin')} />
              <span>重新检测</span>
            </Button>
          </div>
        )
      }
    >
      {!items ? (
        error ? (
          <div className="flex items-center justify-between gap-3 rounded-xl border px-4 py-3 text-sm">
            <span className="flex items-center gap-2 text-destructive">
              <TriangleAlertIcon className="size-4 shrink-0" />
              <span>读不到智能体列表：{error}</span>
            </span>
            <Button size="sm" variant="outline" onClick={() => void load(true)}>
              重试
            </Button>
          </div>
        ) : (
          <div className="divide-y rounded-xl border">
            {Array.from({ length: 5 }).map((_, i) => (
              <div key={i} className="flex items-center justify-between gap-3 px-4 py-3">
                <div className="flex items-center gap-3">
                  <Skeleton className="size-6 rounded-md" />
                  <div className="space-y-1.5">
                    <Skeleton className="h-3.5 w-24" />
                    <Skeleton className="h-3 w-52" />
                  </div>
                </div>
                <Skeleton className="h-5.5 w-10 rounded-full" />
              </div>
            ))}
          </div>
        )
      ) : (
        <div className="divide-y rounded-xl border">
          {items.map((item) => {
            const active = item.installed && item.enabled
            const toggleable = item.installed && !item.locked
            const switchId = `agent-toggle-${item.id}`
            const RowTag = toggleable ? 'label' : 'div'
            return (
              <RowTag
                key={item.id}
                {...(toggleable ? { htmlFor: switchId } : {})}
                className={cn(
                  'flex items-center justify-between gap-4 px-4 py-3 transition-colors duration-150',
                  toggleable && 'cursor-pointer hover:bg-muted/40',
                )}
              >
                <div className="flex min-w-0 items-center gap-3">
                  <AgentMark
                    agent={item.id}
                    className={cn(
                      'size-6 transition-[opacity,filter] duration-150',
                      !item.installed ? 'opacity-35 grayscale' : !item.enabled && 'opacity-45 saturate-0',
                    )}
                  />
                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5">
                      <span className={cn('text-sm font-medium', !active && 'text-muted-foreground')}>{agentLabel[item.id]}</span>
                      {item.locked && (
                        <span className="rounded-md bg-muted px-1.5 py-0.5 text-[11px] font-medium text-muted-foreground">核心</span>
                      )}
                      {item.installed && TRANSPORT_BADGE[item.transport] && (
                        <span className="rounded-md bg-muted px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground">
                          {TRANSPORT_BADGE[item.transport]}
                        </span>
                      )}
                      {item.installed && !item.chat && (
                        <span className="rounded-md bg-muted px-1.5 py-0.5 text-[11px] text-muted-foreground">仅终端</span>
                      )}
                      {!item.installed && <span className="text-xs text-muted-foreground">未安装</span>}
                    </div>
                    <p className="mt-0.5 text-xs leading-relaxed text-muted-foreground">
                      <code className="font-mono text-[11px] text-foreground/75">{item.binary}</code>
                      <span aria-hidden className="mx-1.5 text-muted-foreground/50">
                        ·
                      </span>
                      <span>{item.installed ? AGENT_DESC[item.id] : '未在 PATH 中检测到，安装后点「重新检测」'}</span>
                    </p>
                  </div>
                </div>
                <Switch
                  id={switchId}
                  className="shrink-0"
                  checked={active}
                  disabled={!toggleable || saving === item.id}
                  onCheckedChange={(v) => void toggle(item, v)}
                  title={item.locked ? 'Claude 为核心智能体，不可关闭' : !item.installed ? `未检测到 ${item.binary}` : undefined}
                  aria-label={`启用 ${agentLabel[item.id]}`}
                />
              </RowTag>
            )
          })}
        </div>
      )}
    </Section>
  )
}

type AutoApproveCfg = { secs: number; defaultSecs: number }

const AUTO_CHOICES: [number, string][] = [
  [0, '不自动同意'],
  [3, '3 秒'],
  [5, '5 秒'],
  [15, '15 秒'],
  [30, '30 秒'],
  [60, '60 秒'],
  [120, '2 分钟'],
  [300, '5 分钟'],
  [900, '15 分钟'],
]

function AutoApproveSetting({ agents }: { agents: Agent[] }) {
  const [cfg, setCfg] = useState<AutoApproveCfg>()
  useEffect(() => {
    api<AutoApproveCfg>('/api/chat/auto-approve')
      .then(setCfg)
      .catch((e) => toast.error((e as Error).message))
  }, [])
  async function save(secs: number) {
    try {
      setCfg(await api<AutoApproveCfg>('/api/chat/auto-approve', { method: 'POST', body: { secs } }))
    } catch (e) {
      toast.error(`没存上：${(e as Error).message}`)
    }
  }
  // 手改过 settings.json 的值不在预设里，也列出来
  const choices = cfg && !AUTO_CHOICES.some(([s]) => s === cfg.secs) ? [...AUTO_CHOICES, [cfg.secs, `${cfg.secs} 秒`] as [number, string]] : AUTO_CHOICES
  const cliNames = agents.map((a) => agentLabel[a]).join(' / ')
  return (
    <Section
      title="超时自动同意"
      desc={`${cliNames} 要用工具、等你批准时，等够这么久没人处理就替你同意（网页上的权限卡片回「允许」，终端里的确认框选 Yes），不让对话一直卡着。对话页上有倒计时，可以点「先别自动同意」；正开着终端页时不数。提问、审批计划、/model 这类选择不会自动选。`}
    >
      <div className="divide-y rounded-xl border">
        <Field label="等多久" hint="从请求出现算起">
          <Select disabled={!cfg} value={cfg ? String(cfg.secs) : undefined} onValueChange={(v) => save(Number(v))}>
            <SelectTrigger className="w-full">
              <SelectValue placeholder="…" />
            </SelectTrigger>
            <SelectContent>
              {choices.map(([s, label]) => (
                <SelectItem key={s} value={String(s)}>
                  {label}
                  {s === cfg?.defaultSecs && '（默认）'}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </Field>
      </div>
      {!!cfg?.secs && (
        <p className="flex items-start gap-2 rounded-md bg-amber-500/10 px-3.5 py-2.5 text-xs text-amber-800 dark:text-amber-200">
          <TriangleAlertIcon className="mt-px size-3.5 shrink-0" />
          <span>
            开着的时候，没人看着的请求都会被同意。跳过权限（bypass）模式下还会问的只剩危险操作的检查（比如 rm 的路径可能是空的），它们也一样到点同意。
          </span>
        </p>
      )}
    </Section>
  )
}

function AgentDefaults({ agent, prefs, loaded }: { agent: Agent; prefs?: ChatPrefs; loaded: boolean }) {
  const catalog = useCatalog('', agent)
  const models = catalog?.models ?? []
  const d = prefs?.defaults ?? {}
  const last = newChatSettings(agent, { defaults: {}, last: prefs?.last }) // 只看上次的
  const next = newChatSettings(agent, prefs) // 新对话实际会用的
  const levels = [...new Set(models.flatMap((m) => m.supportedEffortLevels ?? []))]
  if (!levels.length && agent === 'claude' && !catalog) levels.push(...CLAUDE_EFFORTS)

  async function save(patch: ChatChoice) {
    try {
      await saveDefaults(agent, { ...d, ...patch })
    } catch (e) {
      toast.error(`没存上：${(e as Error).message}`)
    }
  }

  // 模型下拉：常用的几个直接列，其余收在「更多」里（components/model-options.tsx）
  const picker = useModelSelect(agent, models, d.model ?? '', (v) => void save({ model: v === LAST ? '' : v }))
  // 「跟着模型」具体是哪一档：按新对话会用的模型算
  const def = effortOf(catalog, { ...next, effort: '' })
  const byModelNow = `跟着模型${def ? `（${def}）` : ''}`
  const byModel = models
    .filter((m) => m.value !== 'default' && m.defaultEffort !== undefined)
    .map((m) => `${optionName(m)} ${m.defaultEffort || '不支持'}`)
    .join(' · ')

  return (
    <Section title={agentLabel[agent]} desc={<>新对话会用：{summary(agent, catalog, next)}</>}>
      <div className="divide-y rounded-xl border">
        <Field label="模型">
          <Select disabled={!loaded} value={d.model || LAST} {...picker.select}>
            <SelectTrigger className="w-full">
              <SelectValue>
                <span className="truncate">{d.model ? modelLabel(catalog, d.model) : lastLabel(modelLabel(catalog, last.model))}</span>
              </SelectValue>
            </SelectTrigger>
            <SelectContent>
              <Option value={LAST} title="和上次一致" hint={`上次：${modelLabel(catalog, last.model)}`} />
              <SelectSeparator />
              {picker.main.map((m) => (
                <Option key={m.value} value={m.value} title={optionName(m)} hint={optionHint(agent, m)} />
              ))}
              {!catalog && <div className="px-2.5 py-2 text-xs text-muted-foreground">正在问 {agentLabel[agent]} 有哪些模型…</div>}
              {d.model && catalog && !models.some((m) => m.value === d.model) && <Option value={d.model} title={d.model} hint="这台机器上的 CLI 没报这个模型" />}
              <MoreModelsItem count={picker.more.length} expanded={picker.expanded} />
              {picker.expanded && picker.more.map((m) => <Option key={m.value} value={m.value} title={optionName(m)} hint={optionHint(agent, m)} />)}
            </SelectContent>
          </Select>
        </Field>
        {levels.length > 0 && (
          <Field label="思考" hint="effort">
            <Select disabled={!loaded} value={d.effort || LAST} onValueChange={(v) => save({ effort: v === LAST ? '' : v })}>
              <SelectTrigger className="w-full">
                <SelectValue>
                  <span className="truncate">{d.effort === EFFORT_BY_MODEL ? byModelNow : d.effort || lastLabel(last.effort || byModelNow)}</span>
                </SelectValue>
              </SelectTrigger>
              <SelectContent>
                <Option value={LAST} title="和上次一致" hint={`上次：${last.effort || '跟着模型'}`} />
                <Option value={EFFORT_BY_MODEL} title="跟着模型" hint={byModel || '不指定，各模型用自己的那一档'} />
                <SelectSeparator />
                {levels.map((e) => (
                  <Option key={e} value={e} title={e} />
                ))}
              </SelectContent>
            </Select>
          </Field>
        )}
        <Field label="权限模式">
          <Select disabled={!loaded} value={d.mode || LAST} onValueChange={(v) => save({ mode: v === LAST ? '' : v })}>
            <SelectTrigger className={cn('w-full', d.mode === dangerMode[agent] && 'text-destructive')}>
              <SelectValue>
                <span className="truncate">{d.mode ? modeText(agent, d.mode) : lastLabel(modeText(agent, last.mode))}</span>
              </SelectValue>
            </SelectTrigger>
            <SelectContent>
              <Option value={LAST} title="和上次一致" hint={`上次：${modeText(agent, last.mode)}`} />
              <SelectSeparator />
              {agentModes[agent].map((m) => (
                <Option key={m} value={m} title={<span className="font-mono">{m}</span>} hint={modeHint[agent][m]} danger={m === dangerMode[agent]} />
              ))}
            </SelectContent>
          </Select>
        </Field>
      </div>
    </Section>
  )
}

function Option({ value, title, hint, danger }: { value: string; title: ReactNode; hint?: string; danger?: boolean }) {
  return (
    <SelectItem value={value} className={cn(danger && 'text-destructive focus:text-destructive')}>
      <span className="grid">
        <span className="flex items-center gap-1">
          {danger && <TriangleAlertIcon className="size-3 text-destructive" />}
          {title}
        </span>
        {hint && <span className={cn('text-xs', danger ? 'text-destructive/80' : 'text-muted-foreground')}>{hint}</span>}
      </span>
    </SelectItem>
  )
}

const lastLabel = (v: string) => `和上次一致 · ${v}`

// 模型选项的值 → 具体的模型名（default 也写成具体是哪个）；目录还没到先写原样
// 「上次用的」是全名（claude-opus-5-5[1m] 或 provider/model）时按目录 displayName / 规则拼出可读名
function modelLabel(catalog: Catalog | undefined, value: string) {
  const m = catalog?.models?.find((x) => x.value === value || x.resolvedModel === value)
  if (m) return optionName(m)
  if (value.startsWith('claude-') || value.includes('/')) return modelName(value, catalog)
  return catalog || value !== 'default' ? modelName(value, catalog) : '…'
}

// 这套设置实际是哪一档 effort：选了就是选的（模型不支持就没有），没选是模型自己的那一档
function effortOf(catalog: Catalog | undefined, s: Settings) {
  const m =
    catalog?.models?.find((x) => x.value === s.model) ??
    catalog?.models?.find(
      (x) => (!!x.resolvedModel && sameModel(x.resolvedModel, s.model)) || (s.model.includes('/') && sameModel(x.value, s.model)),
    )
  if (catalog?.models && !m?.supportedEffortLevels?.length) return ''
  return effectiveEffort(catalog, s) || m?.defaultEffort || ''
}

function summary(agent: Agent, catalog: Catalog | undefined, s: Settings) {
  return [modelLabel(catalog, s.model), effortOf(catalog, s), modeText(agent, s.mode)].filter(Boolean).join(' · ')
}
