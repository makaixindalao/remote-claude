import { useEffect, useId, useState } from 'react'
import { Loader2Icon, MicIcon, TriangleAlertIcon } from 'lucide-react'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Input } from '@/components/ui/input'
import { RadioGroup } from '@/components/ui/radio-group'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { SettingsSection as Section } from '@/components/settings-section'
import { clock, useElapsed } from '@/components/voice-button'
import {
  loadVoiceConfig,
  saveVoiceConfig,
  useVoiceConfig,
  useVoiceInput,
  voiceBlocker,
  VOICE_LANGS,
  type VoiceConfig,
  type VoiceConfigPatch,
  type VoiceInput,
  type VoiceProvider,
} from '@/lib/voice'
import { Field } from '@/views/settings-rc'
import { Choice, SecretInput } from '@/views/settings-translate'

// 设置页的「语音」一页：输入框里那个麦克风用什么把话转成文字（见 lib/voice.ts、../../voice.go）。
// 浏览器自带的识别不用配；另外两种是自己配的接口（地址 + 密钥 + 模型），密钥存在主机上，所有机器共用。

type ApiProvider = Exclude<VoiceProvider, 'browser'>

// 转写接口和对话模型不是一回事，各有各的地址和模型
const PRESETS: Record<ApiProvider, { name: string; baseUrl: string; model: string }[]> = {
  transcribe: [
    { name: 'OpenAI', baseUrl: 'https://api.openai.com/v1', model: 'gpt-transcribe' },
    { name: 'Groq', baseUrl: 'https://api.groq.com/openai/v1', model: 'whisper-large-v3-turbo' },
    { name: '硅基流动', baseUrl: 'https://api.siliconflow.cn/v1', model: 'FunAudioLLM/SenseVoiceSmall' },
  ],
  chat: [
    { name: 'Gemini', baseUrl: 'https://generativelanguage.googleapis.com/v1beta/openai', model: 'gemini-3.5-flash-lite' },
    { name: 'OpenAI', baseUrl: 'https://api.openai.com/v1', model: 'gpt-audio-1.5' },
  ],
}

const AUTO = '__auto__' // Radix Select 不收空字符串

export function VoiceSettings() {
  const cfg = useVoiceConfig()
  const [provider, setProvider] = useState<VoiceProvider>(cfg.provider)
  const [baseUrl, setBaseUrl] = useState(cfg.baseUrl)
  const [model, setModel] = useState(cfg.model)
  const [apiKey, setApiKey] = useState('')
  const [clearKey, setClearKey] = useState(false)
  const [hint, setHint] = useState(cfg.hint)
  const [busy, setBusy] = useState('') // save | toggle
  // 「试一下」认出来的：live = 还在说（浏览器自带的识别边说边出）
  const [heard, setHeard] = useState<{ text: string; live?: boolean } | null>(null)

  function fill(c: VoiceConfig) {
    setProvider(c.provider)
    setBaseUrl(c.baseUrl)
    setModel(c.model)
    setApiKey('')
    setClearKey(false)
    setHint(c.hint)
  }
  useEffect(() => {
    void loadVoiceConfig(true).then(fill)
  }, [])

  const dirty =
    provider !== cfg.provider || baseUrl.trim() !== cfg.baseUrl || model.trim() !== cfg.model || hint.trim() !== cfg.hint || apiKey.trim() !== '' || clearKey

  // 表单现在的样子：保存、试一下都用它
  function payload(): VoiceConfigPatch {
    if (provider === 'browser') return { provider }
    return {
      provider,
      baseUrl: baseUrl.trim(),
      model: model.trim(),
      hint: hint.trim(),
      ...(clearKey ? { clearApiKey: true } : apiKey.trim() ? { apiKey: apiKey.trim() } : {}),
    }
  }

  async function patchNow(patch: VoiceConfigPatch, okMsg?: string) {
    setBusy('toggle')
    try {
      await saveVoiceConfig(patch)
      if (okMsg) toast.success(okMsg)
    } catch (e) {
      toast.error(`没存上：${(e as Error).message}`)
    } finally {
      setBusy('')
    }
  }

  async function onProviderChange(next: VoiceProvider) {
    voice.cancel()
    setHeard(null)
    // 转写接口和对话模型换着选：填的还是另一种的预设模型，清掉免得存错
    if (next !== 'browser' && provider !== 'browser' && PRESETS[provider].some((p) => p.model === model.trim())) setModel('')
    setProvider(next)
    // 浏览器自带的没什么要填，选了就生效；另外两种填完点保存
    if (next === 'browser' && cfg.provider !== 'browser') await patchNow({ provider: 'browser' }, '已切换为浏览器自带的识别')
  }

  async function save() {
    setBusy('save')
    try {
      fill(await saveVoiceConfig(payload()))
      toast.success('识别引擎已保存')
    } catch (e) {
      toast.error(`没存上：${(e as Error).message}`)
    } finally {
      setBusy('')
    }
  }

  const voice = useVoiceInput({
    draft: () => ({ provider, language: cfg.language, patch: payload() }),
    onLive: (text) => setHeard({ text, live: true }),
    onDone: (text) => setHeard({ text }),
    onAbort: () => setHeard(null),
  })

  const enableId = useId()
  const blocker = voiceBlocker(provider)

  return (
    <>
      <Section title="语音输入" desc="点输入框里的麦克风说话，认出来的字放到光标那里，看一眼再发。说着的时候按 Esc 取消">
        <div className="divide-y rounded-xl border">
          <label htmlFor={enableId} className="flex cursor-pointer items-start gap-3.5 px-4 py-3.5 transition-colors hover:bg-muted/40">
            <Checkbox
              id={enableId}
              className="mt-0.5"
              checked={cfg.enabled}
              disabled={busy === 'toggle'}
              onCheckedChange={(v) => void patchNow({ enabled: v === true })}
            />
            <div className="min-w-0 flex-1">
              <div className="text-sm font-medium">在输入框上显示麦克风</div>
              <div className="mt-0.5 text-xs text-muted-foreground">手机上也可以直接用输入法键盘上的语音键，那个不归这里管</div>
            </div>
          </label>
          <Field label="说哪种语言" hint="中英文混着说选中文">
            <Select value={cfg.language || AUTO} onValueChange={(v) => void patchNow({ language: v === AUTO ? '' : v })}>
              <SelectTrigger className="w-full">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value={AUTO}>自动{provider === 'browser' && '（按浏览器的语言）'}</SelectItem>
                {VOICE_LANGS.map((l) => (
                  <SelectItem key={l.code} value={l.code}>
                    {l.label}
                  </SelectItem>
                ))}
                {cfg.language && !VOICE_LANGS.some((l) => l.code === cfg.language) && <SelectItem value={cfg.language}>{cfg.language}</SelectItem>}
              </SelectContent>
            </Select>
          </Field>
        </div>
      </Section>

      <Section
        title="识别引擎"
        desc="Claude Code 这些 CLI 只收文字，所以话都是先转成文字再发。浏览器自带的不用配；想认得更准（中英文混着说、技术名词），配一个识别接口"
      >
        <div className="space-y-4">
          <RadioGroup value={provider} onValueChange={(v) => void onProviderChange(v as VoiceProvider)} className="grid-cols-1 sm:grid-cols-2">
            <Choice value="browser" title="浏览器自带（免费）" hint="边说边出字，不用配" />
            <Choice value="transcribe" title="转写接口" hint="gpt-transcribe / Whisper / SenseVoice" />
            <Choice value="chat" title="能听音频的对话模型" hint="Gemini / GPT audio，混着说也认得准" />
          </RadioGroup>

          {blocker && (
            <p className="flex items-start gap-2 rounded-md bg-amber-500/10 px-3.5 py-2.5 text-xs text-amber-800 dark:text-amber-200">
              <TriangleAlertIcon className="mt-px size-3.5 shrink-0" />
              <span>{blocker}</span>
            </p>
          )}

          {provider === 'browser' ? (
            <p className="text-xs text-muted-foreground">
              声音由浏览器交给它自家的识别服务（Chrome 走 Google，Safari 走 Apple），不经过这台服务器。连不上、或者认得不准，就换另外两种。
            </p>
          ) : (
            <div className="divide-y rounded-xl border">
              <Field
                label="接口地址"
                hint={provider === 'chat' ? '填到 /v1 为止，用的是 /chat/completions' : '填到 /v1 为止，用的是 /audio/transcriptions'}
              >
                <div className="space-y-2">
                  <Input value={baseUrl} placeholder={PRESETS[provider][0].baseUrl} onChange={(e) => setBaseUrl(e.target.value)} />
                  <div className="flex flex-wrap items-center gap-1.5 text-xs text-muted-foreground">
                    <span>快捷填入：</span>
                    {PRESETS[provider].map((p) => (
                      <button
                        key={p.name}
                        type="button"
                        onClick={() => {
                          setBaseUrl(p.baseUrl)
                          setModel(p.model)
                        }}
                        className="rounded-md border px-2 py-0.5 text-foreground transition-colors hover:bg-muted focus-visible:ring-2 focus-visible:ring-ring/50 focus-visible:outline-none"
                      >
                        {p.name}
                      </button>
                    ))}
                  </div>
                </div>
              </Field>
              <Field label="API Key" hint="只存在主机上，不会下发明文；自己起的免密服务可以留空">
                <SecretInput
                  value={apiKey}
                  hasSaved={cfg.hasApiKey}
                  savedHint={cfg.apiKeyHint}
                  cleared={clearKey}
                  emptyPlaceholder="sk-..."
                  label="API Key"
                  onChange={(v) => {
                    setApiKey(v)
                    if (clearKey) setClearKey(false)
                  }}
                  onClear={() => {
                    setApiKey('')
                    setClearKey(true)
                  }}
                />
              </Field>
              <Field label="模型名" hint={provider === 'chat' ? '要能接收音频的模型' : '语音转文字的模型'}>
                <Input value={model} placeholder={PRESETS[provider].map((p) => p.model).join(' / ')} onChange={(e) => setModel(e.target.value)} />
              </Field>
              <Field label="常用词" hint="可选。项目名、术语，空格隔开，帮它把这些词认对">
                <Input value={hint} placeholder="比如 rcweb tmux worktree Claude Code" onChange={(e) => setHint(e.target.value)} />
              </Field>
            </div>
          )}

          <div className="flex flex-wrap items-center gap-2">
            {provider !== 'browser' && (
              <Button disabled={!dirty || !!busy} onClick={() => void save()}>
                {busy === 'save' && <Loader2Icon className="animate-spin" />} 保存
              </Button>
            )}
            <TryButton voice={voice} disabled={!!busy || !!blocker} />
            {provider !== 'browser' && provider !== cfg.provider && <span className="text-xs text-muted-foreground">填完点「保存」才会切换生效；没保存也可以先试</span>}
          </div>

          {heard && (
            <div className="space-y-1.5 rounded-xl border bg-muted/30 p-4">
              <div className="flex items-center gap-1.5 text-xs font-medium">
                <MicIcon className="size-3.5 text-primary" />
                {heard.live ? '正在听…' : '认出来的是'}
              </div>
              <p className="text-sm leading-relaxed break-words whitespace-pre-wrap">{heard.text}</p>
            </div>
          )}
        </div>
      </Section>
    </>
  )
}

// 「说一句试试」：用表单里现在的值（不用先保存）录一句，看认出来的是什么
function TryButton({ voice, disabled }: { voice: VoiceInput; disabled?: boolean }) {
  const { phase } = voice
  const recording = phase === 'recording'
  const secs = useElapsed(recording ? voice.startedAt : 0)
  return (
    <Button variant={recording ? 'destructive' : 'outline'} disabled={disabled && phase === 'idle'} onClick={voice.toggle} className="tabular-nums">
      {phase === 'starting' || phase === 'transcribing' ? <Loader2Icon className="animate-spin" /> : <MicIcon />}
      {phase === 'idle' ? '说一句试试' : phase === 'starting' ? '等麦克风…' : recording ? `说完了点这里 · ${clock(secs)}` : '识别中…'}
    </Button>
  )
}
