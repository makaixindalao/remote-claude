import { useEffect, useId, useState, type CSSProperties, type ReactNode } from 'react'
import {
  BellIcon,
  FolderIcon,
  LanguagesIcon,
  LayersIcon,
  MessageSquareIcon,
  MicIcon,
  MinusIcon,
  MonitorIcon,
  MoonIcon,
  PaletteIcon,
  PlusIcon,
  RadioIcon,
  ServerIcon,
  SquareTerminalIcon,
  SunIcon,
  WaypointsIcon,
  ZapIcon,
  type LucideIcon,
} from 'lucide-react'
import { useTheme } from 'next-themes'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { RadioGroup, RadioGroupItem } from '@/components/ui/radio-group'
import { Glide } from '@/components/glide'
import { Markdown } from '@/components/markdown'
import { PageHeader } from '@/components/page-header'
import { SettingsSection as Section } from '@/components/settings-section'
import {
  canListLocalFonts,
  CUSTOM,
  DEFAULTS,
  FONTS,
  fontAvailable,
  fontStack,
  listLocalFonts,
  setAppearance,
  TERM_SIZE,
  termFontSize,
  TEXT_SIZE,
  useAppearance,
  type FontKind,
} from '@/lib/appearance'
import { useData } from '@/hooks/use-data'
import { isTouch } from '@/lib/format'
import { HOST, HUB_NAME } from '@/lib/host'
import { href, type SettingsTab } from '@/lib/route'
import { swapTheme } from '@/lib/theme-transition'
import { cn } from '@/lib/utils'
import { ChatSettings } from '@/views/settings-chat'
import { MachineSettings } from '@/views/settings-machines'
import { NotifySettings } from '@/views/settings-notify'
import { ProjectSettings } from '@/views/settings-projects'
import { QuickCommandSettings } from '@/views/settings-quick'
import { RemoteControlSettings } from '@/views/settings-rc'
import { TermSettings } from '@/views/settings-term'
import { TranslateSettings } from '@/views/settings-translate'
import { VoiceSettings } from '@/views/settings-voice'
import { ReclaudeSettings } from '@/views/settings-reclaude'
import { WorkflowSettings } from '@/views/settings-workflows'

// 设置页分几页：外观（主题、字体、字号，只存在这个浏览器里，改了当场生效），
// 项目（新建、删除、隐藏）、对话（新对话的默认模型 / effort / 权限）、快捷命令（输入框上方那一排）、终端（闲置多久自动关）、通知、reclaude 和 Remote Control（存在机器上，所有浏览器共用）。
// 存在机器上的那几页是现在看的那台机器的（lib/host.ts）；通知例外，哪台机器上的会话都由主机发，设置也只有主机那一份

const SAMPLE = `字号和字体改了马上生效，**整个页面**都跟着变。The quick brown fox jumps over the lazy dog.

\`\`\`ts
// 0O 1lI {} [] => !== 代码里的中文注释
const total = items.reduce((sum, x) => sum + x.price, 0)
\`\`\``

// 第三项：这一页的设置存在哪。here = 现在看的这台机器上；shared = 存在主机上、所有机器共用；machines = 主机上的机器登记
const TABS: [SettingsTab, string, 'browser' | 'here' | 'hub' | 'shared' | 'machines', LucideIcon][] = [
  ['appearance', '外观', 'browser', PaletteIcon],
  ['machines', '机器', 'machines', ServerIcon],
  ['projects', '项目', 'here', FolderIcon],
  ['chat', '对话', 'here', MessageSquareIcon],
  ['workflows', '工作流', 'here', LayersIcon],
  ['translate', '翻译', 'shared', LanguagesIcon],
  ['voice', '语音', 'shared', MicIcon],
  ['quick', '快捷命令', 'shared', ZapIcon],
  ['term', '终端', 'here', SquareTerminalIcon],
  ['notify', '通知', 'hub', BellIcon],
  ['reclaude', 'reclaude', 'here', WaypointsIcon],
  ['rc', 'Remote Control', 'here', RadioIcon],
]

export function SettingsView({ tab }: { tab: SettingsTab }) {
  const { name, machines } = useData()
  const here = name || HOST || 'VPS'
  const hub = HUB_NAME || machines.find((m) => m.host === '')?.name || 'VPS'
  const where = {
    browser: '只对这个浏览器生效',
    here: `${here} 上的设置，所有浏览器共用`,
    // 看着节点时说明白：通知不分机器，都是主机发的
    hub: `推送到哪、通知哪些存在 ${hub} 上${HOST ? `（${here} 上的会话也由它发）` : ''}；这个浏览器收不收只管这个浏览器`,
    shared: `存在 ${hub} 上，所有机器、所有浏览器共用一套`,
    machines: `登记在 ${hub} 上；这里加的机器都连到它`,
  }[TABS.find(([t]) => t === tab)?.[2] ?? 'browser']
  return (
    <>
      <PageHeader title="设置" subtitle={where} />
      {/* @container/settings 看这一栏自己的宽度（分栏时屏幕够宽、单栏可能很窄）：
          够宽时栏目立在左侧并吸顶，窄栏或手机上放在顶部自动换行，不横向裁切遮挡 */}
      <div className="@container/settings min-h-0 flex-1 overflow-y-auto">
        <div className="mx-auto max-w-3xl space-y-6 p-4 md:space-y-8 md:p-8 @[56rem]/settings:flex @[56rem]/settings:max-w-5xl @[56rem]/settings:items-start @[56rem]/settings:gap-8 @[56rem]/settings:space-y-0 @[64rem]/settings:gap-10">
          <nav
            aria-label="设置栏目"
            className="relative isolate flex flex-wrap gap-1 border-b pb-3.5 @[56rem]/settings:sticky @[56rem]/settings:top-8 @[56rem]/settings:-mt-1.5 @[56rem]/settings:min-w-48 @[56rem]/settings:shrink-0 @[56rem]/settings:flex-col @[56rem]/settings:flex-nowrap @[56rem]/settings:gap-0.5 @[56rem]/settings:border-b-0 @[56rem]/settings:pb-0"
          >
            {/* 选中的那一页底下垫的底，换页时滑过去 */}
            <Glide selector='[aria-current="page"]' className="bg-muted" />
            {TABS.map(([t, label, , Icon]) => (
              <Button
                key={t}
                asChild
                size="sm"
                variant="ghost"
                aria-current={tab === t ? 'page' : undefined}
                className={cn(
                  'gap-1.5 px-2 aria-[current=page]:bg-muted aria-[current=page]:text-foreground @[56rem]/settings:w-full @[56rem]/settings:justify-start @[56rem]/settings:gap-2.5 @[56rem]/settings:px-3',
                  tab !== t && 'text-muted-foreground',
                )}
              >
                <a href={href.settings(t)}>
                  <Icon className={cn('size-3.5 @[56rem]/settings:size-4', tab !== t && 'opacity-70')} />
                  <span>{label}</span>
                </a>
              </Button>
            ))}
          </nav>
          <div className="min-w-0 flex-1 space-y-10">
            {tab === 'chat' ? (
              <ChatSettings />
            ) : tab === 'workflows' ? (
              <WorkflowSettings />
            ) : tab === 'translate' ? (
              <TranslateSettings />
            ) : tab === 'voice' ? (
              <VoiceSettings />
            ) : tab === 'quick' ? (
              <QuickCommandSettings />
            ) : tab === 'term' ? (
              <TermSettings />
            ) : tab === 'notify' ? (
              <NotifySettings />
            ) : tab === 'reclaude' ? (
              <ReclaudeSettings />
            ) : tab === 'rc' ? (
              <RemoteControlSettings />
            ) : tab === 'machines' ? (
              <MachineSettings />
            ) : tab === 'projects' ? (
              <ProjectSettings />
            ) : (
              <AppearanceSettings />
            )}
          </div>
        </div>
      </div>
    </>
  )
}

function AppearanceSettings() {
  // 预设字体的名字用它自己的字体显示：编进来的几款先都挂上（只挂 @font-face，用到的字形才下载）
  useEffect(() => {
    for (const f of [...FONTS.sans, ...FONTS.mono]) void f.load?.()
  }, [])

  return (
    <>
      <Section title="主题">
        <ThemePicker />
      </Section>
      <Section title="界面字体" desc="菜单、对话正文">
        <FontPicker kind="sans" />
      </Section>
      <Section title="代码字体" desc="代码块、工具输出、终端">
        <FontPicker kind="mono" />
      </Section>
      <Section title="字号">
        <SizeSettings />
      </Section>
      <Section title="预览">
        <Preview />
      </Section>
      <Button variant="outline" onClick={() => setAppearance(DEFAULTS)}>
        字体和字号恢复默认
      </Button>
    </>
  )
}

function ThemePicker() {
  const { theme, setTheme } = useTheme()
  const options = [
    ['system', '跟随系统', MonitorIcon],
    ['light', '浅色', SunIcon],
    ['dark', '深色', MoonIcon],
  ] as const
  return (
    <div className="relative isolate inline-flex gap-0.5 rounded-xl border p-1">
      <Glide selector='[aria-pressed="true"]' className="bg-muted" />
      {options.map(([value, label, Icon]) => (
        <Button
          key={value}
          size="sm"
          variant="ghost"
          aria-pressed={theme === value}
          className={cn('px-3.5 aria-pressed:bg-muted aria-pressed:text-foreground', theme !== value && 'text-muted-foreground')}
          onClick={() => swapTheme(() => setTheme(value))}
        >
          <Icon /> {label}
        </Button>
      ))}
    </div>
  )
}

// 一块能点的选项：单选圈 + 名字 + 说明
function Choice({ value, title, hint, style }: { value: string; title: ReactNode; hint: string; style?: CSSProperties }) {
  return (
    <label className="flex cursor-pointer items-center gap-3.5 rounded-xl border px-4 py-3 transition-colors hover:bg-muted/50 has-data-[state=checked]:border-primary has-data-[state=checked]:bg-primary/5">
      <RadioGroupItem value={value} />
      <div className="min-w-0">
        <div className="truncate text-sm" style={style}>
          {title}
        </div>
        <div className="mt-0.5 truncate text-xs text-muted-foreground">{hint}</div>
      </div>
    </label>
  )
}

function FontPicker({ kind }: { kind: FontKind }) {
  const look = useAppearance()
  return (
    <div className="space-y-3">
      <RadioGroup value={look[kind]} onValueChange={(v) => setAppearance({ [kind]: v })} className="grid-cols-1 sm:grid-cols-2">
        {FONTS[kind].map((f) => (
          <Choice key={f.id} value={f.id} title={f.label} hint={f.hint} style={{ fontFamily: fontStack(kind, { ...look, [kind]: f.id }) }} />
        ))}
        <Choice value={CUSTOM} title="自定义" hint="用本机装的字体" />
      </RadioGroup>
      {look[kind] === CUSTOM && <CustomFont kind={kind} />}
    </div>
  )
}

function CustomFont({ kind }: { kind: FontKind }) {
  const field = kind === 'sans' ? 'sansCustom' : 'monoCustom'
  const value = useAppearance()[field]
  const [local, setLocal] = useState<string[]>([])
  const listId = useId()
  const missing = value.trim() !== '' && !fontAvailable(value)

  async function loadLocal() {
    try {
      const fonts = await listLocalFonts()
      setLocal(fonts)
      toast.success(`找到 ${fonts.length} 款本机字体，在输入框里挑`)
    } catch (e) {
      toast.error(`读不到本机字体：${(e as Error).message}`)
    }
  }

  return (
    <div className="space-y-2.5 rounded-xl border bg-muted/30 p-4">
      <div className="flex gap-2">
        <Input
          value={value}
          list={listId}
          placeholder={kind === 'sans' ? '比如 LXGW WenKai, Sarasa UI SC' : '比如 Sarasa Mono SC, Maple Mono'}
          onChange={(e) => setAppearance({ [field]: e.target.value })}
          className="bg-background"
          style={{ fontFamily: fontStack(kind) }}
        />
        {canListLocalFonts() && (
          <Button variant="outline" className="shrink-0" onClick={loadLocal}>
            列出本机字体
          </Button>
        )}
        <datalist id={listId}>
          {local.map((f) => (
            <option key={f} value={f} />
          ))}
        </datalist>
      </div>
      <p className="text-xs text-muted-foreground">填字体名，逗号隔开可以写好几个，前面的没有就用后面的；都没有就用系统默认。</p>
      {missing && (
        <p className="text-xs text-destructive">这个浏览器里找不到「{value.trim()}」。字体名要和本机装的一致；Safari 不让网页用自己装的字体，换 Chrome / Edge 试试。</p>
      )}
    </div>
  )
}

function SizeSettings() {
  const look = useAppearance()
  const touch = isTouch()
  const termSize = termFontSize(look, touch)
  return (
    <div className="divide-y rounded-xl border">
      <SizeRow
        label="正文字号"
        hint="界面上其余的字按同样比例放大缩小"
        value={look.textSize}
        min={TEXT_SIZE.min}
        max={TEXT_SIZE.max}
        isDefault={look.textSize === DEFAULTS.textSize}
        onChange={(n) => setAppearance({ textSize: n })}
        onReset={() => setAppearance({ textSize: DEFAULTS.textSize })}
      />
      <SizeRow
        label="终端字号"
        hint={`网页终端和对话页右侧的 shell · 默认 ${touch ? 12 : 13}px`}
        value={termSize}
        min={TERM_SIZE.min}
        max={TERM_SIZE.max}
        isDefault={look.termSize === 0}
        onChange={(n) => setAppearance({ termSize: n })}
        onReset={() => setAppearance({ termSize: 0 })}
      />
    </div>
  )
}

function SizeRow(props: {
  label: string
  hint: string
  value: number
  min: number
  max: number
  isDefault: boolean
  onChange: (n: number) => void
  onReset: () => void
}) {
  const { label, hint, value, min, max, isDefault, onChange, onReset } = props
  return (
    <div className="flex flex-wrap items-center gap-x-4 gap-y-2 px-4 py-3.5">
      <div className="min-w-0 flex-1">
        <div className="text-sm">{label}</div>
        <div className="mt-0.5 text-xs text-muted-foreground">{hint}</div>
      </div>
      <div className="flex items-center gap-1.5">
        {!isDefault && (
          <Button size="sm" variant="ghost" className="text-muted-foreground" onClick={onReset}>
            默认
          </Button>
        )}
        <Button size="icon-sm" variant="outline" disabled={value <= min} onClick={() => onChange(value - 1)} aria-label="小一号">
          <MinusIcon />
        </Button>
        <span className="w-12 text-center text-sm tabular-nums">{value}px</span>
        <Button size="icon-sm" variant="outline" disabled={value >= max} onClick={() => onChange(value + 1)} aria-label="大一号">
          <PlusIcon />
        </Button>
      </div>
    </div>
  )
}

// 照对话页的样子摆一段：用户气泡、回复正文、代码块，再加一行终端
function Preview() {
  const look = useAppearance()
  return (
    <div className="space-y-3 rounded-xl border bg-background p-5">
      <div className="flex justify-end">
        <div className="max-w-[85%] rounded-2xl rounded-br-md bg-muted px-4 py-2.5 text-sm">帮我把字体换成 JetBrains Mono，字号调大一点</div>
      </div>
      <Markdown text={SAMPLE} className="text-sm leading-relaxed" />
      <pre
        className="overflow-x-auto rounded-lg bg-[#1f1e1d] px-4 py-3 text-[#ecebe6]"
        style={{ fontFamily: fontStack('mono', look), fontSize: termFontSize(look, isTouch()) }}
      >
        <span className="text-[#7ecf8a]">~/remote-claude</span> $ claude{'\n'}
        <span className="text-[#d97757]">✻</span> Welcome to Claude Code!
      </pre>
    </div>
  )
}
