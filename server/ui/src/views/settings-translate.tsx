import { useEffect, useId, useState } from 'react'
import { EyeIcon, EyeOffIcon, LanguagesIcon, Loader2Icon } from 'lucide-react'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Input } from '@/components/ui/input'
import { RadioGroup, RadioGroupItem } from '@/components/ui/radio-group'
import { Markdown } from '@/components/markdown'
import { SettingsSection as Section } from '@/components/settings-section'
import {
  loadTranslateConfig,
  providerLabel,
  saveTranslateConfig,
  testTranslateConfig,
  useTranslateConfig,
  type TranslateConfigPatch,
  type TranslateDisplay,
  type TranslateProvider,
  type TranslateTestResult,
} from '@/lib/translate'
import { Field } from '@/views/settings-rc'

// 设置页的「翻译」一页：勾选开启后，检测到英文思考过程或模型回复自动译为简体中文。
// 支持免费 Google 翻译、微软翻译（免密 Edge / 官方 Azure）、火山翻译（AccessKey ID/Secret）与 OpenAI 兼容 API，
// 存在主机上（见 ../../translate.go），所有机器共用。

const PRESETS: { name: string; baseUrl: string; model: string }[] = [
  { name: 'OpenAI', baseUrl: 'https://api.openai.com/v1', model: 'gpt-4o-mini' },
  { name: 'DeepSeek', baseUrl: 'https://api.deepseek.com/v1', model: 'deepseek-chat' },
  { name: 'Gemini', baseUrl: 'https://generativelanguage.googleapis.com/v1beta/openai', model: 'gemini-2.5-flash' },
  { name: 'Ollama', baseUrl: 'http://127.0.0.1:11434/v1', model: 'qwen2.5:7b' },
]

export function TranslateSettings() {
  const cfg = useTranslateConfig()
  const [provider, setProvider] = useState<TranslateProvider>(cfg.provider)

  // OpenAI 兼容接口表单
  const [baseUrl, setBaseUrl] = useState(cfg.baseUrl)
  const [model, setModel] = useState(cfg.model)
  const [apiKey, setApiKey] = useState('')
  const [clearKey, setClearKey] = useState(false)

  // 火山翻译表单
  const [volcAK, setVolcAK] = useState(cfg.volcAccessKeyId)
  const [volcSK, setVolcSK] = useState('')
  const [clearVolcSK, setClearVolcSK] = useState(false)

  // 微软翻译（可选 Azure 密钥）表单
  const [msKey, setMsKey] = useState('')
  const [clearMsKey, setClearMsKey] = useState(false)
  const [msRegion, setMsRegion] = useState(cfg.microsoftRegion)

  const [busy, setBusy] = useState('') // save | test | toggle
  const [testRes, setTestRes] = useState<TranslateTestResult | null>(null)

  useEffect(() => {
    void loadTranslateConfig(true).then((fresh) => {
      setProvider(fresh.provider)
      setBaseUrl(fresh.baseUrl)
      setModel(fresh.model)
      setApiKey('')
      setClearKey(false)
      setVolcAK(fresh.volcAccessKeyId)
      setVolcSK('')
      setClearVolcSK(false)
      setMsKey('')
      setClearMsKey(false)
      setMsRegion(fresh.microsoftRegion)
    })
  }, [])

  const openAIDirty =
    provider !== cfg.provider ||
    baseUrl.trim() !== cfg.baseUrl ||
    model.trim() !== cfg.model ||
    apiKey.trim() !== '' ||
    clearKey

  const volcDirty =
    provider !== cfg.provider ||
    volcAK.trim() !== cfg.volcAccessKeyId ||
    volcSK.trim() !== '' ||
    clearVolcSK

  const msDirty =
    provider !== cfg.provider ||
    msRegion.trim() !== cfg.microsoftRegion ||
    msKey.trim() !== '' ||
    clearMsKey

  async function patchNow(patch: TranslateConfigPatch, okMsg?: string) {
    setBusy('toggle')
    try {
      await saveTranslateConfig(patch)
      if (okMsg) toast.success(okMsg)
    } catch (e) {
      toast.error(`没存上：${(e as Error).message}`)
    } finally {
      setBusy('')
    }
  }

  async function onProviderChange(next: TranslateProvider) {
    setProvider(next)
    setTestRes(null)
    if (next === 'google') {
      await patchNow({ provider: 'google' }, '已切换为 Google 翻译（免费）')
      return
    }
    if (next === 'microsoft') {
      await patchNow({ provider: 'microsoft' }, cfg.hasMicrosoftKey ? '已切换为微软翻译（Azure）' : '已切换为微软翻译（免费）')
      return
    }
    if (next === 'volc') {
      if (cfg.volcAccessKeyId && cfg.hasVolcSecret && volcAK.trim() === cfg.volcAccessKeyId && !volcSK.trim() && !clearVolcSK) {
        await patchNow({ provider: 'volc' }, '已切换为火山翻译')
      }
      return
    }
    // 切到 OpenAI 时，如果之前已经保存过地址和模型则立即生效；否则等用户填完点保存
    if (cfg.baseUrl && cfg.model && baseUrl.trim() === cfg.baseUrl && model.trim() === cfg.model && !apiKey.trim() && !clearKey) {
      await patchNow({ provider: 'openai' }, '已切换为 OpenAI 兼容 API')
    }
  }

  function buildProviderPayload(p: TranslateProvider): TranslateConfigPatch {
    switch (p) {
      case 'google':
        return { provider: 'google' }
      case 'microsoft':
        return {
          provider: 'microsoft',
          microsoftRegion: msRegion.trim(),
          ...(clearMsKey ? { clearMicrosoftKey: true } : msKey.trim() ? { microsoftApiKey: msKey.trim() } : {}),
        }
      case 'volc':
        return {
          provider: 'volc',
          volcAccessKeyId: volcAK.trim(),
          ...(clearVolcSK ? { clearVolcSecret: true } : volcSK.trim() ? { volcAccessKeySecret: volcSK.trim() } : {}),
        }
      case 'openai':
        return {
          provider: 'openai',
          baseUrl: baseUrl.trim(),
          model: model.trim(),
          ...(clearKey ? { clearApiKey: true } : apiKey.trim() ? { apiKey: apiKey.trim() } : {}),
        }
    }
  }

  async function saveCurrentProvider() {
    setBusy('save')
    try {
      const saved = await saveTranslateConfig(buildProviderPayload(provider))
      setProvider(saved.provider)
      setBaseUrl(saved.baseUrl)
      setModel(saved.model)
      setApiKey('')
      setClearKey(false)
      setVolcAK(saved.volcAccessKeyId)
      setVolcSK('')
      setClearVolcSK(false)
      setMsKey('')
      setClearMsKey(false)
      setMsRegion(saved.microsoftRegion)
      toast.success('翻译引擎已保存')
    } catch (e) {
      toast.error(`没存上：${(e as Error).message}`)
    } finally {
      setBusy('')
    }
  }

  async function runTest() {
    setBusy('test')
    setTestRes(null)
    try {
      const res = await testTranslateConfig(buildProviderPayload(provider))
      setTestRes(res)
      toast.success(`翻译正常（${res.durationMs}ms）`)
    } catch (e) {
      toast.error(`测试失败：${(e as Error).message}`)
    } finally {
      setBusy('')
    }
  }

  const enableId = useId()
  const thinkingId = useId()
  const replyId = useId()

  return (
    <>
      <Section title="自动翻译" desc="检测到英文思考过程或模型回复时自动译为简体中文；代码块、行内代码、链接与文件路径保持原样">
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
              <div className="text-sm font-medium">启用自动翻译（英文 → 中文）</div>
              <div className="mt-0.5 text-xs text-muted-foreground">勾选后立即对对话页与会话记录生效；对话页右上角也可随时开关</div>
            </div>
          </label>

          <Field label="翻译范围" hint="只对勾选的部分生效">
            <div className="flex flex-wrap items-center gap-x-6 gap-y-2 py-1">
              <label htmlFor={thinkingId} className="flex cursor-pointer items-center gap-2 text-sm">
                <Checkbox
                  id={thinkingId}
                  checked={cfg.thinking}
                  disabled={busy === 'toggle'}
                  onCheckedChange={(v) => void patchNow({ thinking: v === true })}
                />
                <span>思考过程</span>
              </label>
              <label htmlFor={replyId} className="flex cursor-pointer items-center gap-2 text-sm">
                <Checkbox
                  id={replyId}
                  checked={cfg.reply}
                  disabled={busy === 'toggle'}
                  onCheckedChange={(v) => void patchNow({ reply: v === true })}
                />
                <span>模型回复</span>
              </label>
            </div>
          </Field>
        </div>
      </Section>

      <Section title="译文展示">
        <RadioGroup
          value={cfg.display}
          onValueChange={(v) => void patchNow({ display: v as TranslateDisplay })}
          className="grid-cols-1 sm:grid-cols-2"
        >
          <Choice value="replace" title="显示中文译文" hint="直接展示中文，每条可点按钮一键切回英文原文" />
          <Choice value="bilingual" title="双语对照" hint="保留英文原文，在下方展示中文译文" />
        </RadioGroup>
      </Section>

      <Section title="翻译引擎" desc="Google 与微软翻译均可免费开箱即用；也可配置火山翻译或 OpenAI 兼容 API 获得更稳定的吞吐与排版">
        <div className="space-y-4">
          <RadioGroup value={provider} onValueChange={(v) => void onProviderChange(v as TranslateProvider)} className="grid-cols-1 sm:grid-cols-2">
            <Choice value="google" title="Google 翻译（免费）" hint="开箱即用，无需 API Key" />
            <Choice value="microsoft" title="微软翻译" hint="免密开箱即用，可选填 Azure API Key" />
            <Choice value="volc" title="火山翻译" hint="字节跳动机器翻译，填 AccessKey" />
            <Choice value="openai" title="OpenAI 兼容 API" hint="DeepSeek / GPT / Gemini / 本地 Ollama" />
          </RadioGroup>

          {provider === 'google' && (
            <div className="flex flex-wrap items-center gap-3">
              <Button variant="outline" disabled={!!busy} onClick={() => void runTest()}>
                {busy === 'test' && <Loader2Icon className="animate-spin" />} 试一下 Google 翻译
              </Button>
              <span className="text-xs text-muted-foreground">结果会在服务端与浏览器缓存，同一段英文不会重复请求</span>
            </div>
          )}

          {provider === 'microsoft' && (
            <div className="space-y-3">
              <div className="divide-y rounded-xl border">
                <Field label="Azure API Key" hint="可选。留空默认使用微软免费翻译；填入后自动走官方 Azure Translator（F0 免费层每月 200 万字）">
                  <SecretInput
                    value={msKey}
                    hasSaved={cfg.hasMicrosoftKey}
                    savedHint={cfg.microsoftKeyHint}
                    cleared={clearMsKey}
                    emptyPlaceholder="留空则使用微软免费翻译"
                    label="Azure API Key"
                    onChange={(v) => {
                      setMsKey(v)
                      if (clearMsKey) setClearMsKey(false)
                    }}
                    onClear={() => {
                      setMsKey('')
                      setClearMsKey(true)
                    }}
                  />
                </Field>
                <Field label="区域 Region" hint="可选。多区域或指定区域的 Azure 资源填写（如 eastasia），全局资源或免费模式留空">
                  <Input value={msRegion} placeholder="如 eastasia / southeastasia" onChange={(e) => setMsRegion(e.target.value)} />
                </Field>
              </div>
              <div className="flex flex-wrap items-center gap-2">
                <Button disabled={!msDirty || !!busy} onClick={() => void saveCurrentProvider()}>
                  {busy === 'save' && <Loader2Icon className="animate-spin" />} 保存
                </Button>
                <Button variant="outline" disabled={!!busy} onClick={() => void runTest()}>
                  {busy === 'test' && <Loader2Icon className="animate-spin" />} 试一下微软翻译
                </Button>
              </div>
            </div>
          )}

          {provider === 'volc' && (
            <div className="space-y-3">
              <div className="divide-y rounded-xl border">
                <Field label="AccessKey ID" hint="在火山引擎控制台「访问控制 → 密钥管理」创建，并确保已开通机器翻译服务">
                  <Input value={volcAK} placeholder="AKLT..." autoComplete="off" onChange={(e) => setVolcAK(e.target.value)} />
                </Field>
                <Field label="AccessKey Secret" hint="仅保存在主机本地，用于服务端 HMAC-SHA256 签名，页面不回显明文">
                  <SecretInput
                    value={volcSK}
                    hasSaved={cfg.hasVolcSecret}
                    savedHint={cfg.volcSecretHint}
                    cleared={clearVolcSK}
                    emptyPlaceholder="填写对应的 AccessKey Secret"
                    label="AccessKey Secret"
                    onChange={(v) => {
                      setVolcSK(v)
                      if (clearVolcSK) setClearVolcSK(false)
                    }}
                    onClear={() => {
                      setVolcSK('')
                      setClearVolcSK(true)
                    }}
                  />
                </Field>
              </div>
              <div className="flex flex-wrap items-center gap-2">
                <Button disabled={!volcDirty || !!busy} onClick={() => void saveCurrentProvider()}>
                  {busy === 'save' && <Loader2Icon className="animate-spin" />} 保存
                </Button>
                <Button variant="outline" disabled={!!busy} onClick={() => void runTest()}>
                  {busy === 'test' && <Loader2Icon className="animate-spin" />} 试一下火山翻译
                </Button>
                {provider !== cfg.provider && (
                  <span className="text-xs text-muted-foreground">填完 AccessKey ID 与 Secret 后点「保存」才会切换生效</span>
                )}
              </div>
            </div>
          )}

          {provider === 'openai' && (
            <div className="space-y-3">
              <div className="divide-y rounded-xl border">
                <Field label="接口地址" hint="填到 /v1 为止，或直接填完整的 /chat/completions 地址">
                  <div className="space-y-2">
                    <Input value={baseUrl} placeholder="https://api.openai.com/v1" onChange={(e) => setBaseUrl(e.target.value)} />
                    <div className="flex flex-wrap items-center gap-1.5 text-xs text-muted-foreground">
                      <span>快捷填入：</span>
                      {PRESETS.map((p) => (
                        <button
                          key={p.name}
                          type="button"
                          onClick={() => {
                            setBaseUrl(p.baseUrl)
                            if (!model.trim()) setModel(p.model)
                          }}
                          className="rounded-md border px-2 py-0.5 text-foreground transition-colors hover:bg-muted focus-visible:ring-2 focus-visible:ring-ring/50 focus-visible:outline-none"
                        >
                          {p.name}
                        </button>
                      ))}
                    </div>
                  </div>
                </Field>

                <Field label="API Key" hint="仅保存在主机本地，不会下发明文；本地 Ollama 等免密服务可留空">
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

                <Field label="模型名" hint="建议使用延迟低、性价比高的模型">
                  <Input value={model} placeholder="gpt-4o-mini / deepseek-chat / gemini-2.5-flash" onChange={(e) => setModel(e.target.value)} />
                </Field>
              </div>

              <div className="flex flex-wrap items-center gap-2">
                <Button disabled={!openAIDirty || !!busy} onClick={() => void saveCurrentProvider()}>
                  {busy === 'save' && <Loader2Icon className="animate-spin" />} 保存
                </Button>
                <Button variant="outline" disabled={!!busy} onClick={() => void runTest()}>
                  {busy === 'test' && <Loader2Icon className="animate-spin" />} 试一下
                </Button>
                {provider !== cfg.provider && (
                  <span className="text-xs text-muted-foreground">填完地址与模型后点「保存」才会切换生效</span>
                )}
              </div>
            </div>
          )}

          {testRes && (
            <div className="space-y-2 rounded-xl border bg-muted/30 p-4 text-xs">
              <div className="flex items-center gap-1.5 font-medium text-foreground">
                <LanguagesIcon className="size-3.5 text-primary" />
                <span>
                  测试通过 · {providerLabel({ provider: testRes.provider, model: testRes.model ?? '', hasMicrosoftKey: !!testRes.azure })} · {testRes.durationMs}ms
                </span>
              </div>
              <div className="text-muted-foreground">原文：{testRes.sample}</div>
              <div className="border-t border-border/70 pt-2">
                <Markdown text={testRes.translated} className="text-sm leading-relaxed" />
              </div>
            </div>
          )}
        </div>
      </Section>
    </>
  )
}

// 密钥输入框：存着的不回显，留空 = 不动它。语音那一页也用（settings-voice.tsx）
export function SecretInput({
  value,
  hasSaved,
  savedHint,
  cleared,
  emptyPlaceholder,
  label,
  onChange,
  onClear,
}: {
  value: string
  hasSaved: boolean
  savedHint?: string
  cleared: boolean
  emptyPlaceholder: string
  label: string
  onChange: (v: string) => void
  onClear: () => void
}) {
  const [show, setShow] = useState(false)
  return (
    <div className="flex gap-2">
      <div className="relative flex-1">
        <Input
          type={show ? 'text' : 'password'}
          value={value}
          autoComplete="new-password"
          placeholder={hasSaved && !cleared ? `已保存（${savedHint ?? '••••'}），留空保持不变` : emptyPlaceholder}
          onChange={(e) => onChange(e.target.value)}
          className="pr-9"
        />
        <button
          type="button"
          aria-label={show ? `隐藏 ${label}` : `显示 ${label}`}
          onClick={() => setShow((s) => !s)}
          className="absolute top-1/2 right-2 -translate-y-1/2 rounded p-1 text-muted-foreground hover:text-foreground"
        >
          {show ? <EyeOffIcon className="size-3.5" /> : <EyeIcon className="size-3.5" />}
        </button>
      </div>
      {hasSaved && !cleared && (
        <Button type="button" variant="outline" className="shrink-0" onClick={onClear}>
          清除
        </Button>
      )}
    </div>
  )
}

export function Choice({ value, title, hint }: { value: string; title: string; hint: string }) {
  return (
    <label className="flex cursor-pointer items-center gap-3.5 rounded-xl border px-4 py-3 transition-colors hover:bg-muted/50 has-data-[state=checked]:border-primary has-data-[state=checked]:bg-primary/5">
      <RadioGroupItem value={value} />
      <div className="min-w-0">
        <div className="truncate text-sm">{title}</div>
        <div className="mt-0.5 truncate text-xs text-muted-foreground">{hint}</div>
      </div>
    </label>
  )
}
