import type { Agent } from '@/lib/agents'
import type { Catalog, ModelInfo } from '@/lib/api'

// 模型在页面上一律显示具体是哪个：claude-opus-5-5[1m] → Opus 5.5 (1M)，不显示「Default」「opus」这种别名。
// 实际回复的模型可能和选的不一样（Opus 5.5 被降成 5、4.8 回），sameModel 比较时不看 [1m] 和日期后缀 ——
// 请求发的是 claude-opus-5-5[1m]，应答里写的是 claude-opus-5-5

const cap = (s: string) => s.charAt(0).toUpperCase() + s.slice(1)

// 新格式 claude-opus-4-8、claude-haiku-4-5-20251001；老格式 claude-3-5-sonnet-20241022
const NEW = /^claude-([a-z]+)-(\d+)(?:-(\d{1,2}))?(?:-\d{8})?(\[1m\])?$/i
const OLD = /^claude-(\d+)(?:-(\d{1,2}))?-([a-z]+)(?:-\d{8})?(\[1m\])?$/i

// claudeName：认得出来的 claude 全名 → 人看的名字，认不出来返回 undefined
export function claudeName(id: string) {
  let m = NEW.exec(id)
  if (m) return `${cap(m[1])} ${m[3] ? `${m[2]}.${m[3]}` : m[2]}${m[4] ? ' (1M)' : ''}`
  m = OLD.exec(id)
  if (m) return `${cap(m[3])} ${m[2] ? `${m[1]}.${m[2]}` : m[1]}${m[4] ? ' (1M)' : ''}`
}

// modelName：全名 → 名字。claude 的按规则拼；codex / grok / agy / omp / opencode 在目录里找它的 displayName，找不到就原样
export function modelName(id: string, catalog?: Catalog) {
  const exact = catalog?.models?.find((m) => m.value === id || m.resolvedModel === id)
  const claude = claudeName(id)
  if (claude) return claude
  if (exact) return exact.displayName
  return catalog?.models?.find((m) => (m.resolvedModel && sameModel(m.resolvedModel, id)) || sameModel(m.value, id))?.displayName ?? id
}

// 目录里一个选项显示成什么：provider/model 直接用目录的 displayName；claude 别名按全名拼（default 也显示成具体的模型）
export function optionName(m: ModelInfo) {
  if (m.value.includes('/')) return m.displayName
  return (m.resolvedModel && claudeName(m.resolvedModel)) || m.displayName
}

const base = (id: string) => id.replace(/\[[^\]]*\]$/, '').replace(/-\d{8}$/, '').toLowerCase()
const stripProvider = (id: string) => {
  const i = id.indexOf('/')
  return i >= 0 ? id.slice(i + 1) : id
}

export const sameModel = (a: string, b: string) => {
  const ba = base(a)
  const bb = base(b)
  if (ba === bb) return true
  return ba.includes('/') !== bb.includes('/') && stripProvider(ba) === stripProvider(bb)
}

// 常用的几个直接列在模型下拉里，其余收进「更多」（2026-10-19 提：「可选择模型太多了，只要 fable-5.1 / opus-5-5 / opus-5」；
// 2026-12-17 Fable 换成 5.2；2026-12-22 Opus 5.5 换成 5.6）。
// 按全名认，不按 opus、fable 这些别名：别名以后指到新模型时，这三个还从各自全名的那一项里认出来；
// 带 [1m] 的算同一个模型（settings.json 里默认是 opus[1m] 时目录里多出的那一项，见 ../../catalog.go）
export const FAVORITE_MODELS = ['claude-fable-5-2', 'claude-opus-5-6', 'claude-opus-5']

// splitModels：目录拆成直接列出来的 main（常用的几个按上面的顺序；现在选的那个不在里面也带上，不然下拉里看不到勾）
// 和收在「更多」里的 more。default 一律进「更多」—— 它解析到的模型和常用项一样时不重复列一遍。
// 只有 claude 的目录这么分，codex / grok 的本来就没几个
export function splitModels(agent: Agent, models: ModelInfo[], current: string) {
  if (agent !== 'claude') return { main: models, more: [] as ModelInfo[] }
  const rank = (m: ModelInfo) => (m.value === 'default' ? -1 : FAVORITE_MODELS.findIndex((f) => sameModel(f, m.resolvedModel || m.value)))
  const main = models.filter((m) => rank(m) >= 0).sort((a, b) => rank(a) - rank(b))
  const more = models.filter((m) => rank(m) < 0)
  const pinned = more.find((m) => m.value === current)
  return pinned ? { main: [...main, pinned], more: more.filter((m) => m !== pinned) } : { main, more }
}
