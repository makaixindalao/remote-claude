import { useEffect, useRef, useState, useSyncExternalStore } from 'react'
import { toast } from 'sonner'
import { api } from '@/lib/api'
import { checkBuild } from '@/lib/build'
import { readLocal, writeLocal } from '@/lib/cache'
import { isTouch } from '@/lib/format'

// 语音输入（后端见 ../../voice.go）：点麦克风说话，认出来的字交给输入框，不自动发。
// CLI 只收文字，所以是在浏览器这头先转成文字。识别引擎三选一（设置 → 语音，存在主机上）：
//   - browser：浏览器自带的语音识别（Web Speech API），边说边出字，声音不经过 rcweb
//   - transcribe / chat：这里录音、转成 16kHz 单声道 WAV，传给主机，主机带着密钥转给识别接口，说完才出字

export type VoiceProvider = 'browser' | 'transcribe' | 'chat'

export type VoiceConfig = {
  enabled: boolean
  provider: VoiceProvider
  baseUrl: string
  model: string
  hasApiKey: boolean
  apiKeyHint?: string
  language: string // zh / en …；空 = 自动
  hint: string // 常说的词
}

export type VoiceConfigPatch = {
  enabled?: boolean
  provider?: VoiceProvider
  baseUrl?: string
  apiKey?: string
  clearApiKey?: boolean
  model?: string
  language?: string
  hint?: string
}

export type VoiceResult = { text: string; provider: VoiceProvider; model: string; durationMs: number }

// 语言：给转写接口的是这个代码本身，浏览器自带的识别要带地区的写法
export const VOICE_LANGS: { code: string; label: string; speech: string }[] = [
  { code: 'zh', label: '中文', speech: 'zh-CN' },
  { code: 'en', label: 'English', speech: 'en-US' },
  { code: 'ja', label: '日本語', speech: 'ja-JP' },
  { code: 'ko', label: '한국어', speech: 'ko-KR' },
]

// 一次最多说这么久，到点自己停下来去识别
export const VOICE_MAX_SECONDS = 300

// ---- 配置：主机上那一份，本地留个缓存，首屏就知道要不要显示麦克风 ----

function normalizeConfig(raw?: Partial<VoiceConfig> | null): VoiceConfig {
  return {
    enabled: raw?.enabled ?? true,
    provider: raw?.provider === 'transcribe' || raw?.provider === 'chat' ? raw.provider : 'browser',
    baseUrl: raw?.baseUrl ?? '',
    model: raw?.model ?? '',
    hasApiKey: !!raw?.hasApiKey,
    apiKeyHint: raw?.apiKeyHint,
    language: raw?.language ?? '',
    hint: raw?.hint ?? '',
  }
}

let config: VoiceConfig = normalizeConfig(readLocal<Partial<VoiceConfig>>('voice-config', ''))
let loadedFromServer = false
let loadingConfig: Promise<VoiceConfig> | undefined
const configSubs = new Set<() => void>()

function publishConfig(next: VoiceConfig) {
  config = normalizeConfig(next)
  writeLocal('voice-config', config, '')
  configSubs.forEach((fn) => fn())
}

export function loadVoiceConfig(force = false): Promise<VoiceConfig> {
  if (!force && loadedFromServer && !loadingConfig) return Promise.resolve(config)
  loadingConfig ??= api<VoiceConfig>('/api/voice/config', { hub: true })
    .then((c) => {
      loadedFromServer = true
      publishConfig(c)
      return config
    })
    .catch(() => config)
    .finally(() => {
      loadingConfig = undefined
    })
  return loadingConfig
}

function subscribeConfig(cb: () => void) {
  configSubs.add(cb)
  void loadVoiceConfig()
  return () => {
    configSubs.delete(cb)
  }
}

export function useVoiceConfig(): VoiceConfig {
  return useSyncExternalStore(subscribeConfig, () => config)
}

export async function saveVoiceConfig(patch: VoiceConfigPatch): Promise<VoiceConfig> {
  const saved = await api<VoiceConfig>('/api/voice/config', { method: 'POST', hub: true, body: patch })
  loadedFromServer = true
  publishConfig(saved)
  return config
}

export function voiceProviderLabel(cfg: Pick<VoiceConfig, 'provider' | 'model'>): string {
  if (cfg.provider === 'browser') return '浏览器自带的识别'
  return cfg.model || (cfg.provider === 'chat' ? '对话模型' : '转写接口')
}

// ---- 录音 → WAV ----

const WAV_RATE = 16000 // 语音识别的模型都按 16kHz 听，再高是白传

// 混成单声道、降到 16kHz。降采样是每一小段取平均（顺带滤掉高频），说话声够用了
function toMono(buf: AudioBuffer): { samples: Float32Array; rate: number } {
  const n = buf.length
  const mono = new Float32Array(n)
  for (let c = 0; c < buf.numberOfChannels; c++) {
    const ch = buf.getChannelData(c)
    for (let i = 0; i < n; i++) mono[i] += ch[i] / buf.numberOfChannels
  }
  const ratio = buf.sampleRate / WAV_RATE
  if (ratio <= 1) return { samples: mono, rate: buf.sampleRate }
  const out = new Float32Array(Math.floor(n / ratio))
  for (let i = 0; i < out.length; i++) {
    const from = Math.floor(i * ratio)
    const to = Math.min(n, Math.max(from + 1, Math.floor((i + 1) * ratio)))
    let sum = 0
    for (let j = from; j < to; j++) sum += mono[j]
    out[i] = sum / (to - from)
  }
  return { samples: out, rate: WAV_RATE }
}

// 16 位 PCM 的 WAV：44 字节的头 + 采样
function encodeWav(samples: Float32Array, rate: number): Blob {
  const view = new DataView(new ArrayBuffer(44 + samples.length * 2))
  const ascii = (at: number, s: string) => {
    for (let i = 0; i < s.length; i++) view.setUint8(at + i, s.charCodeAt(i))
  }
  ascii(0, 'RIFF')
  view.setUint32(4, 36 + samples.length * 2, true)
  ascii(8, 'WAVE')
  ascii(12, 'fmt ')
  view.setUint32(16, 16, true)
  view.setUint16(20, 1, true) // PCM
  view.setUint16(22, 1, true) // 单声道
  view.setUint32(24, rate, true)
  view.setUint32(28, rate * 2, true)
  view.setUint16(32, 2, true)
  view.setUint16(34, 16, true)
  ascii(36, 'data')
  view.setUint32(40, samples.length * 2, true)
  for (let i = 0; i < samples.length; i++) {
    const s = Math.max(-1, Math.min(1, samples[i]))
    view.setInt16(44 + i * 2, s < 0 ? s * 0x8000 : s * 0x7fff, true)
  }
  return new Blob([view], { type: 'audio/wav' })
}

async function decodeAudio(blob: Blob): Promise<AudioBuffer> {
  const Ctx = window.AudioContext ?? (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext
  if (!Ctx) throw new Error('没有 AudioContext')
  const ctx = new Ctx()
  try {
    const data = await blob.arrayBuffer()
    // 回调的写法老 Safari 也认；新的浏览器同时还返回一个 promise，失败两边都会报，接住免得算成没人管的错
    return await new Promise<AudioBuffer>((resolve, reject) => {
      void ctx.decodeAudioData(data, resolve, reject)?.catch(() => {})
    })
  } finally {
    void ctx.close().catch(() => {})
  }
}

type Prepared = { file: Blob; name: string; seconds: number; silent: boolean }

// 浏览器录出来的是 webm（Chrome / Firefox）或 mp4（Safari），识别接口不一定都收（对话模型一般只收 wav / mp3）：
// 解出来转成 WAV 再传。解不出来就原样传，转写接口多半也认
async function prepareAudio(blob: Blob): Promise<Prepared> {
  let buf: AudioBuffer
  try {
    buf = await decodeAudio(blob)
  } catch {
    const ext = /mp4|m4a|aac/.test(blob.type) ? 'mp4' : /ogg/.test(blob.type) ? 'ogg' : 'webm'
    return { file: blob, name: `voice.${ext}`, seconds: NaN, silent: false }
  }
  const { samples, rate } = toMono(buf)
  let peak = 0
  for (let i = 0; i < samples.length; i++) peak = Math.max(peak, Math.abs(samples[i]))
  // 麦克风静音着、选错了设备时录下来的是一条直线。拦在这里：这种录音发过去，转写模型会编一句话出来
  return { file: encodeWav(samples, rate), name: 'voice.wav', seconds: samples.length / rate, silent: peak < 0.005 }
}

// 传给主机去识别。draft：设置页「试一下」用的、表单里还没保存的值
export async function transcribeAudio(file: Blob, name: string, draft?: VoiceConfigPatch, signal?: AbortSignal): Promise<VoiceResult> {
  const form = new FormData()
  if (draft) form.append('config', JSON.stringify(draft))
  form.append('audio', file, name)
  const res = await fetch('/api/voice/transcribe', { method: 'POST', body: form, signal })
  checkBuild(res.headers.get('X-Rcweb-Build'))
  if (res.status === 401) {
    window.dispatchEvent(new Event('rcweb:unauthorized'))
    throw new Error('登录已失效')
  }
  const data = await res.json().catch(() => ({}))
  if (!res.ok) throw new Error(data.error || `识别失败（${res.status}）`)
  return data as VoiceResult
}

// ---- 两种说话的方式：都是开一场（Session），过程中往外报事 ----

type Events = {
  recording: () => void // 麦克风开了，可以说了
  transcribing: () => void // 说完了，在等识别结果
  live: (text: string) => void // 边说边出的字：每次都是从头到现在的全文
  done: (text: string) => void // 正常收尾，最后的全文（没听到就是空的）
  fail: (message: string) => void
}

// stop：说完了，去识别。cancel：不要了，之后什么都不再报
type Session = { stop: () => void; cancel: () => void }

const NO_PERMISSION = '麦克风没给权限：点地址栏左边的图标，把这个站点的麦克风改成「允许」'

function micError(e: unknown): string {
  const name = (e as { name?: string })?.name
  if (name === 'NotAllowedError' || name === 'SecurityError') return NO_PERMISSION
  if (name === 'NotFoundError' || name === 'OverconstrainedError') return '没找到麦克风'
  if (name === 'NotReadableError') return '麦克风打不开，可能被别的程序占着'
  return `开不了麦克风：${(e as Error)?.message || name || '不知道为什么'}`
}

async function startRecorder(draft: VoiceConfigPatch | undefined, ev: Events): Promise<Session> {
  const stream = await navigator.mediaDevices.getUserMedia({
    audio: { channelCount: 1, echoCancellation: true, noiseSuppression: true, autoGainControl: true },
  })
  const release = () => stream.getTracks().forEach((t) => t.stop())
  const mimeType = ['audio/webm;codecs=opus', 'audio/webm', 'audio/mp4', 'audio/ogg;codecs=opus'].find((m) => MediaRecorder.isTypeSupported(m))
  let rec: MediaRecorder
  try {
    rec = new MediaRecorder(stream, mimeType ? { mimeType } : undefined)
  } catch (e) {
    release()
    throw e
  }

  const chunks: Blob[] = []
  const upload = new AbortController()
  let cancelled = false
  rec.ondataavailable = (e) => {
    if (e.data.size) chunks.push(e.data)
  }
  rec.onstop = async () => {
    release()
    clearTimeout(limit)
    if (cancelled) return
    ev.transcribing()
    try {
      const audio = await prepareAudio(new Blob(chunks, { type: rec.mimeType || mimeType || 'audio/webm' }))
      if (cancelled) return
      if (audio.seconds < 0.4) return ev.fail('太短了，没录上：点一下开始说，说完再点一下')
      if (audio.silent) return ev.fail('没录到声音：看看麦克风是不是静音了、系统里选的是不是这一个')
      const res = await transcribeAudio(audio.file, audio.name, draft, upload.signal)
      if (!cancelled) ev.done(res.text)
    } catch (e) {
      if (!cancelled) ev.fail((e as Error).message || '识别失败')
    }
  }
  // 不分片：Safari 分片录的 mp4 自己都解不开
  rec.start()
  const limit = setTimeout(() => rec.state === 'recording' && rec.stop(), VOICE_MAX_SECONDS * 1000)
  ev.recording()
  return {
    stop: () => {
      if (rec.state === 'recording') rec.stop()
    },
    cancel: () => {
      cancelled = true
      upload.abort()
      if (rec.state !== 'inactive') rec.stop()
      else release()
    },
  }
}

// Web Speech API：Chrome 里叫 webkitSpeechRecognition（新版两个名字都有），TypeScript 自带的类型里没有它
type SpeechRec = {
  lang: string
  continuous: boolean
  interimResults: boolean
  onstart: (() => void) | null
  onresult: ((e: { results: ArrayLike<ArrayLike<{ transcript: string }>> }) => void) | null
  onerror: ((e: { error: string }) => void) | null
  onend: (() => void) | null
  start(): void
  stop(): void
  abort(): void
}

function speechCtor(): (new () => SpeechRec) | undefined {
  const w = window as unknown as { SpeechRecognition?: new () => SpeechRec; webkitSpeechRecognition?: new () => SpeechRec }
  return w.SpeechRecognition ?? w.webkitSpeechRecognition
}

function speechError(code: string): string {
  switch (code) {
    case 'not-allowed':
    case 'service-not-allowed':
      return NO_PERMISSION
    case 'audio-capture':
      return '没找到麦克风'
    case 'network':
      return '浏览器自带的识别连不上它的服务（Chrome 用的是 Google 的）。到「设置 → 语音」换一个识别接口'
    case 'language-not-supported':
      return '浏览器自带的识别不支持这个语言，到「设置 → 语音」换一个'
    default:
      return `语音识别出错了（${code}）`
  }
}

function startBrowser(language: string, ev: Events): Session {
  const rec = new (speechCtor()!)()
  // 它没有「自动」：没指定就按浏览器的语言
  rec.lang = language ? (VOICE_LANGS.find((l) => l.code === language)?.speech ?? language) : navigator.language || 'zh-CN'
  rec.interimResults = true
  // 一直听到点停为止。手机上不行：安卓 Chrome 这样会把同一句话重复报好几遍，那就一句一停
  rec.continuous = !isTouch()
  let text = ''
  let cancelled = false
  let failed = false
  rec.onstart = () => ev.recording()
  rec.onresult = (e) => {
    let all = ''
    for (let i = 0; i < e.results.length; i++) all += e.results[i][0].transcript
    text = all
    if (!cancelled) ev.live(all)
  }
  rec.onerror = (e) => {
    // aborted 是自己取消的；no-speech 是一直没说话，到 onend 按「没听到」收尾
    if (cancelled || failed || e.error === 'aborted' || e.error === 'no-speech') return
    failed = true
    ev.fail(speechError(e.error))
  }
  rec.onend = () => {
    clearTimeout(limit)
    if (!cancelled && !failed) ev.done(text)
  }
  rec.start()
  const limit = setTimeout(() => rec.stop(), VOICE_MAX_SECONDS * 1000)
  return {
    stop: () => rec.stop(),
    cancel: () => {
      cancelled = true
      clearTimeout(limit)
      rec.abort()
    },
  }
}

// 现在这个浏览器用不了语音输入的原因；能用就是 null
export function voiceBlocker(provider: VoiceProvider): string | null {
  if (!window.isSecureContext) return '浏览器只在 https 或 localhost 下才给用麦克风。换 Tailscale（自带 https），或者给主机配上证书再来'
  if (provider === 'browser') {
    return speechCtor() ? null : '这个浏览器没有自带的语音识别。到「设置 → 语音」配一个识别接口，或者换 Chrome / Safari'
  }
  return typeof navigator.mediaDevices?.getUserMedia === 'function' && typeof MediaRecorder !== 'undefined' ? null : '这个浏览器录不了音'
}

// ---- 给输入框用的 ----

export type VoicePhase = 'idle' | 'starting' | 'recording' | 'transcribing'

// 没出结果就结束了：cancel = 自己取消的（Esc、再点一下），fail = 出错，empty = 没听到说话
export type VoiceAbort = 'cancel' | 'fail' | 'empty'

export type VoiceOptions = {
  onLive?: (text: string) => void // 浏览器自带的识别才有：边说边出的字，每次都是这一场从头到现在的全文
  onDone: (text: string) => void // 认完了：这一场的全文
  onAbort?: (why: VoiceAbort) => void
  // 设置页「试一下」：不用存着的配置，用表单里的
  draft?: () => { provider: VoiceProvider; language: string; patch: VoiceConfigPatch }
}

export type VoiceInput = {
  phase: VoicePhase
  startedAt: number // 开始说的时间（毫秒），recording 时有用
  toggle: () => void // 闲着：开始；在录：说完了；别的时候：取消
  cancel: () => void
}

export function useVoiceInput(options: VoiceOptions): VoiceInput {
  const cfg = useVoiceConfig()
  const [phase, setPhase] = useState<VoicePhase>('idle')
  const [startedAt, setStartedAt] = useState(0)
  const session = useRef<Session | null>(null)
  const run = useRef(0) // 第几场：取消、重开以后，上一场迟到的事不作数
  const opts = useRef(options)
  opts.current = options

  function end(why?: VoiceAbort) {
    session.current = null
    setPhase('idle')
    if (why) opts.current.onAbort?.(why)
  }

  async function start() {
    const draft = opts.current.draft?.()
    const provider = draft?.provider ?? cfg.provider
    const blocker = voiceBlocker(provider)
    if (blocker) {
      toast.error(blocker)
      return
    }
    const id = ++run.current
    const mine = () => run.current === id
    const ev: Events = {
      recording: () => {
        if (!mine()) return
        setStartedAt(Date.now())
        setPhase('recording')
      },
      transcribing: () => mine() && setPhase('transcribing'),
      live: (text) => mine() && opts.current.onLive?.(text),
      done: (text) => {
        if (!mine()) return
        if (!text.trim()) {
          end('empty')
          toast('没听清，再说一次')
          return
        }
        end()
        opts.current.onDone(text.trim())
      },
      fail: (message) => {
        if (!mine()) return
        end('fail')
        toast.error(message)
      },
    }
    setPhase('starting')
    try {
      const s = provider === 'browser' ? startBrowser(draft?.language ?? cfg.language, ev) : await startRecorder(draft?.patch, ev)
      if (mine()) session.current = s
      else s.cancel() // 还在等麦克风权限的时候就取消了
    } catch (e) {
      if (!mine()) return
      end('fail')
      toast.error(micError(e))
    }
  }

  function cancel() {
    if (phase === 'idle' && !session.current) return
    run.current++
    session.current?.cancel()
    end('cancel')
  }

  function toggle() {
    if (phase === 'idle') void start()
    else if (phase === 'recording') session.current?.stop()
    else cancel()
  }

  // 说着、等着的时候按 Esc = 不要了。抢在别人前面拿（对话在跑的时候 Esc 本来是中断 Claude，见 composer.tsx）
  const cancelRef = useRef(cancel)
  cancelRef.current = cancel
  useEffect(() => {
    if (phase === 'idle') return
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== 'Escape' || e.isComposing) return
      e.preventDefault()
      e.stopPropagation()
      cancelRef.current()
    }
    document.addEventListener('keydown', onKey, true)
    return () => document.removeEventListener('keydown', onKey, true)
  }, [phase])

  // 页面拆了：麦克风别还开着
  useEffect(
    () => () => {
      run.current++
      session.current?.cancel()
    },
    [],
  )

  return { phase, startedAt, toggle, cancel }
}
