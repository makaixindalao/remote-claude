import { useEffect, useState } from 'react'
import type { Agent } from '@/lib/agents'
import { api, type Catalog } from '@/lib/api'
import { readLocal, writeLocal } from '@/lib/cache'
import { onHostChange } from '@/lib/host'

// 新对话还没开始时也要知道有哪些模型、斜杠命令。后端会起一个短命的 CLI 进程去问（rcweb 刚重启时要二十来秒），
// 所以上次问到的存在浏览器里（lib/cache.ts），先用它，后台再问一次，到了就换上。按 CLI + 项目缓存 Promise，同一组只问一次
const cache = new Map<string, Promise<Catalog>>()
onHostChange(() => cache.clear()) // 另一台机器上同名的项目是另一回事

export function useCatalog(project: string | undefined, agent: Agent = 'claude') {
  const key = `catalog.${agent}.${project ?? ''}`
  const [catalog, setCatalog] = useState<Catalog | undefined>(() => (project === undefined ? undefined : readLocal<Catalog>(key)))
  useEffect(() => {
    if (project === undefined) return
    let alive = true
    setCatalog(readLocal<Catalog>(key)) // 换了 CLI / 项目：先换成那一组缓存的（没有就是空），上一组的不能留着
    const k = `${agent}\0${project}`
    let p = cache.get(k)
    if (!p) {
      p = api<Catalog>(`/api/catalog?project=${encodeURIComponent(project)}&agent=${agent}`)
      p.then((c) => writeLocal(key, c)).catch(() => cache.delete(k))
      cache.set(k, p)
    }
    p.then((c) => alive && setCatalog(c)).catch(() => {})
    return () => {
      alive = false
    }
  }, [project, agent, key])
  return catalog
}
