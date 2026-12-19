import { useCallback, useEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react'
import { api } from '@/lib/api'
import { readLocal, writeLocal } from '@/lib/cache'
import { shouldTranslateToChinese } from '@/lib/lang'

export { shouldTranslateToChinese }

// 自动翻译模块前端核心：
//   - 配置存在主机上（/api/translate/config，所有机器与浏览器共用），本地 localStorage 留一份缓存，首屏零闪烁
//   - shouldTranslateToChinese：剥离代码块、行内代码、链接与路径后再判断英文占比，避免把含代码的中文回复误判成英文
//   - LRU 缓存 + 并发队列（最多 3 路，最新入队优先，确保对话底部最新消息先译出来）

export type TranslateProvider = 'google' | 'microsoft' | 'mymemory' | 'volc' | 'openai'
export type TranslateDisplay = 'replace' | 'bilingual'

export type TranslateConfig = {
  enabled: boolean
  thinking: boolean
  reply: boolean
  provider: TranslateProvider
  display: TranslateDisplay
  baseUrl: string
  model: string
  hasApiKey: boolean
  apiKeyHint?: string
  volcAccessKeyId: string
  hasVolcSecret: boolean
  volcSecretHint?: string
  hasMicrosoftKey: boolean
  microsoftKeyHint?: string
  microsoftRegion: string
  myMemoryEmails: string[]
  // 今天额度已用完、在冷却的身份（email 为空 = 匿名），until 是 ISO 时间
  myMemoryExhausted: { email: string; until: string }[]
}

export type TranslateConfigPatch = {
  enabled?: boolean
  thinking?: boolean
  reply?: boolean
  provider?: TranslateProvider
  display?: TranslateDisplay
  baseUrl?: string
  apiKey?: string
  clearApiKey?: boolean
  model?: string
  volcAccessKeyId?: string
  volcAccessKeySecret?: string
  clearVolcSecret?: boolean
  microsoftApiKey?: string
  clearMicrosoftKey?: boolean
  microsoftRegion?: string
  myMemoryEmails?: string[]
}

export type TranslateTestResult = {
  ok: boolean
  sample: string
  translated: string
  provider: TranslateProvider
  model?: string
  azure?: boolean
  dailyQuota?: number
  durationMs: number
}

function normProvider(p?: string): TranslateProvider {
  if (p === 'microsoft' || p === 'mymemory' || p === 'volc' || p === 'openai') return p
  return 'google'
}

function normalizeConfig(raw?: Partial<TranslateConfig> | null): TranslateConfig {
  return {
    enabled: !!raw?.enabled,
    thinking: raw?.thinking ?? true,
    reply: raw?.reply ?? true,
    provider: normProvider(raw?.provider),
    display: raw?.display === 'bilingual' ? 'bilingual' : 'replace',
    baseUrl: raw?.baseUrl ?? '',
    model: raw?.model ?? '',
    hasApiKey: !!raw?.hasApiKey,
    apiKeyHint: raw?.apiKeyHint,
    volcAccessKeyId: raw?.volcAccessKeyId ?? '',
    hasVolcSecret: !!raw?.hasVolcSecret,
    volcSecretHint: raw?.volcSecretHint,
    hasMicrosoftKey: !!raw?.hasMicrosoftKey,
    microsoftKeyHint: raw?.microsoftKeyHint,
    microsoftRegion: raw?.microsoftRegion ?? '',
    myMemoryEmails: Array.isArray(raw?.myMemoryEmails) ? raw.myMemoryEmails : [],
    myMemoryExhausted: Array.isArray(raw?.myMemoryExhausted) ? raw.myMemoryExhausted : [],
  }
}

let config: TranslateConfig = normalizeConfig(readLocal<Partial<TranslateConfig>>('translate-config', ''))
let loadedFromServer = false
let loadingConfig: Promise<TranslateConfig> | undefined
const configSubs = new Set<() => void>()

function publishConfig(next: TranslateConfig) {
  config = normalizeConfig(next)
  writeLocal('translate-config', config, '')
  configSubs.forEach((fn) => fn())
}

export function loadTranslateConfig(force = false): Promise<TranslateConfig> {
  if (!force && loadedFromServer && !loadingConfig) return Promise.resolve(config)
  loadingConfig ??= api<TranslateConfig>('/api/translate/config', { hub: true })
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
  void loadTranslateConfig()
  return () => {
    configSubs.delete(cb)
  }
}

export function useTranslateConfig(): TranslateConfig {
  return useSyncExternalStore(subscribeConfig, () => config)
}

export function getTranslateConfig(): TranslateConfig {
  return config
}

export async function saveTranslateConfig(patch: TranslateConfigPatch): Promise<TranslateConfig> {
  const saved = await api<TranslateConfig>('/api/translate/config', { method: 'POST', hub: true, body: patch })
  loadedFromServer = true
  publishConfig(saved)
  return config
}

// 顶栏快速切换：先乐观更新本地状态让界面立刻响应，落盘失败再回滚
export async function toggleTranslate(enabled: boolean): Promise<TranslateConfig> {
  const prev = config
  publishConfig({ ...prev, enabled })
  try {
    return await saveTranslateConfig({ enabled })
  } catch (e) {
    publishConfig(prev)
    throw e
  }
}

export function testTranslateConfig(patch?: TranslateConfigPatch): Promise<TranslateTestResult> {
  return api<TranslateTestResult>('/api/translate/test', { method: 'POST', hub: true, body: patch ?? {} })
}

export function providerLabel(cfg: Pick<TranslateConfig, 'provider' | 'model'> & { hasMicrosoftKey?: boolean }): string {
  switch (cfg.provider) {
    case 'microsoft':
      return cfg.hasMicrosoftKey ? '微软翻译（Azure）' : '微软翻译'
    case 'mymemory':
      return 'MyMemory 翻译'
    case 'volc':
      return '火山翻译'
    case 'openai':
      return cfg.model ? `OpenAI · ${cfg.model}` : 'OpenAI 兼容 API'
    default:
      return 'Google 翻译'
  }
}

// ---- 前端 LRU 缓存 + 并发队列 ----

const MAX_CACHE = 400
const MAX_CONCURRENT = 3

const cache = new Map<string, string>()
const inflight = new Map<string, Promise<string>>()

type QueueJob = {
  key: string
  text: string
  signal?: AbortSignal
  resolve: (val: string) => void
  reject: (err: Error) => void
}

const queue: QueueJob[] = []
let activeCount = 0

type CacheScopeCfg = Pick<TranslateConfig, 'provider' | 'baseUrl' | 'model' | 'volcAccessKeyId' | 'hasMicrosoftKey'>

function makeScopeKey(cfg: CacheScopeCfg): string {
  switch (cfg.provider) {
    case 'openai':
      return `${cfg.provider}\0${cfg.baseUrl}\0${cfg.model}`
    case 'microsoft':
      return `${cfg.provider}\0${cfg.hasMicrosoftKey ? 'azure' : 'free'}`
    case 'volc':
      return `${cfg.provider}\0${cfg.volcAccessKeyId}`
    default:
      return cfg.provider
  }
}

function makeCacheKey(cfg: CacheScopeCfg, text: string): string {
  return `${makeScopeKey(cfg)}\0${text}`
}

export function peekTranslation(cfg: CacheScopeCfg, text: string): string | undefined {
  const key = makeCacheKey(cfg, text)
  const hit = cache.get(key)
  if (hit !== undefined) {
    // LRU 刷新位置
    cache.delete(key)
    cache.set(key, hit)
  }
  return hit
}

function storeTranslation(key: string, val: string) {
  cache.delete(key)
  cache.set(key, val)
  while (cache.size > MAX_CACHE) {
    const oldest = cache.keys().next().value
    if (oldest === undefined) break
    cache.delete(oldest)
  }
}

export function clearTranslateCache() {
  cache.clear()
  inflight.clear()
  while (queue.length) {
    queue.pop()?.reject(new DOMException('已取消', 'AbortError'))
  }
}

function pumpQueue() {
  while (activeCount < MAX_CONCURRENT && queue.length > 0) {
    // LIFO：优先翻译刚进入视口的新消息（对话底部最新回复）
    const job = queue.pop()!
    if (job.signal?.aborted) {
      job.reject(new DOMException('已取消', 'AbortError'))
      continue
    }
    const existing = inflight.get(job.key)
    if (existing) {
      existing.then(job.resolve, job.reject)
      continue
    }
    activeCount++
    const p = api<{ translated: string }>('/api/translate', { method: 'POST', hub: true, body: { text: job.text } })
      .then((res) => {
        storeTranslation(job.key, res.translated)
        return res.translated
      })
      .finally(() => {
        inflight.delete(job.key)
        activeCount--
        pumpQueue()
      })
    inflight.set(job.key, p)
    p.then(job.resolve, job.reject)
  }
}

export function requestTranslation(cfg: CacheScopeCfg, text: string, signal?: AbortSignal): Promise<string> {
  const key = makeCacheKey(cfg, text)
  const cached = peekTranslation(cfg, text)
  if (cached !== undefined) return Promise.resolve(cached)
  const running = inflight.get(key)
  if (running) return running
  if (signal?.aborted) return Promise.reject(new DOMException('已取消', 'AbortError'))

  return new Promise<string>((resolve, reject) => {
    const cleanup = () => signal?.removeEventListener('abort', onAbort)
    const job: QueueJob = {
      key,
      text,
      signal,
      resolve: (v) => {
        cleanup()
        resolve(v)
      },
      reject: (e) => {
        cleanup()
        reject(e)
      },
    }
    const onAbort = () => {
      const idx = queue.indexOf(job)
      if (idx >= 0) {
        queue.splice(idx, 1)
        reject(new DOMException('已取消', 'AbortError'))
      }
    }
    if (signal) signal.addEventListener('abort', onAbort, { once: true })
    queue.push(job)
    pumpQueue()
  })
}

// ---- React Hooks ----

// 监听元素是否进入视口附近（上下多留 400px 提前翻译），长历史会话不必一次性翻译全部旧消息
export function useNearViewport(enabled: boolean) {
  const ref = useRef<HTMLDivElement>(null)
  const [seen, setSeen] = useState(false)
  useEffect(() => {
    if (!enabled || seen) return
    const el = ref.current
    if (!el || typeof IntersectionObserver === 'undefined') {
      setSeen(true)
      return
    }
    const io = new IntersectionObserver(
      (entries) => {
        if (entries.some((e) => e.isIntersecting)) {
          setSeen(true)
          io.disconnect()
        }
      },
      { rootMargin: '400px 0px' },
    )
    io.observe(el)
    return () => io.disconnect()
  }, [enabled, seen])
  return { ref, seen }
}

export type TranslationState = {
  shouldTranslate: boolean
  status: 'idle' | 'loading' | 'done' | 'error'
  translated?: string
  error?: string
  retry: () => void
}

export function useTranslation(text: string, kind: 'thinking' | 'reply', active: boolean): TranslationState {
  const cfg = useTranslateConfig()
  const scopeOn = cfg.enabled && (kind === 'thinking' ? cfg.thinking : cfg.reply)
  const isEnglish = useMemo(() => (scopeOn ? shouldTranslateToChinese(text) : false), [scopeOn, text])
  const shouldTranslate = scopeOn && isEnglish
  const cacheScope = makeScopeKey(cfg)
  const syncHit = shouldTranslate ? peekTranslation(cfg, text) : undefined

  const [state, setState] = useState<{ key: string; status: 'idle' | 'loading' | 'done' | 'error'; translated?: string; error?: string }>({
    key: '',
    status: 'idle',
  })
  const [attempt, setAttempt] = useState(0)
  const retry = useCallback(() => setAttempt((n) => n + 1), [])

  const targetKey = `${cacheScope}\0${text}`

  useEffect(() => {
    if (!shouldTranslate || !active) return
    const hit = peekTranslation(cfg, text)
    if (hit !== undefined) {
      setState({ key: targetKey, status: 'done', translated: hit })
      return
    }
    const ctrl = new AbortController()
    let alive = true
    setState({ key: targetKey, status: 'loading' })
    requestTranslation(cfg, text, ctrl.signal)
      .then((translated) => {
        if (alive) setState({ key: targetKey, status: 'done', translated })
      })
      .catch((err: unknown) => {
        if (!alive || ctrl.signal.aborted) return
        const msg = err instanceof Error ? err.message : '翻译失败'
        setState({ key: targetKey, status: 'error', error: msg })
      })
    return () => {
      alive = false
      ctrl.abort()
    }
  }, [
    shouldTranslate,
    active,
    targetKey,
    attempt,
    cfg.hasApiKey,
    cfg.apiKeyHint,
    cfg.hasVolcSecret,
    cfg.volcSecretHint,
    cfg.hasMicrosoftKey,
    cfg.microsoftKeyHint,
    cfg.myMemoryEmails.join('\n'),
  ])

  if (!shouldTranslate) {
    return { shouldTranslate: false, status: 'idle', retry }
  }
  if (syncHit !== undefined) {
    return { shouldTranslate: true, status: 'done', translated: syncHit, retry }
  }
  if (state.key === targetKey) {
    return { shouldTranslate: true, status: state.status, translated: state.translated, error: state.error, retry }
  }
  return { shouldTranslate: true, status: active ? 'loading' : 'idle', retry }
}
