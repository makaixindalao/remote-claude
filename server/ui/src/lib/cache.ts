// 浏览器里的缓存：打开页面先把上次看到的摆出来，再在后台去服务器要最新的，到了就换上。
//   - 小的（侧栏的项目 / tmux / 会话列表、模型目录、新对话的默认值）：localStorage，同步读，首屏就有
//   - 大的（会话记录的最后一页、对话的快照）：IndexedDB，按条数封顶，挤掉最久没打开的
// 读写失败（隐私模式、配额满了、被浏览器清掉）一律当作没有缓存，页面照常从服务器拿。
// 退出登录时全部清掉（clearCache）：同一台电脑换人用，别留着别人的对话

const PREFIX = 'rcweb.cache.'

export function readLocal<T>(key: string): T | undefined {
  try {
    const raw = localStorage.getItem(PREFIX + key)
    return raw ? (JSON.parse(raw) as T) : undefined
  } catch {
    return undefined
  }
}

export function writeLocal(key: string, value: unknown) {
  try {
    localStorage.setItem(PREFIX + key, JSON.stringify(value))
  } catch {
    /* 配额满了、隐私模式：这次记不住而已 */
  }
}

// ---- IndexedDB ----

const DB = 'rcweb'
const STORE = 'kv'
const MAX_BIG = 60 // 会话记录 + 对话快照一共留这么多条

type Row = { key: string; value: unknown; at: number }

let dbp: Promise<IDBDatabase | null> | undefined

function db() {
  dbp ??= new Promise((resolve) => {
    try {
      const req = indexedDB.open(DB, 1)
      req.onupgradeneeded = () => req.result.createObjectStore(STORE, { keyPath: 'key' }).createIndex('at', 'at')
      req.onsuccess = () => resolve(req.result)
      req.onerror = () => resolve(null)
      req.onblocked = () => resolve(null)
    } catch {
      resolve(null)
    }
  })
  return dbp
}

const done = <T>(req: IDBRequest<T>) =>
  new Promise<T | undefined>((resolve) => {
    req.onsuccess = () => resolve(req.result)
    req.onerror = () => resolve(undefined)
  })

export async function readBig<T>(key: string): Promise<T | undefined> {
  const d = await db()
  if (!d) return undefined
  try {
    const row = (await done(d.transaction(STORE).objectStore(STORE).get(key))) as Row | undefined
    return row?.value as T | undefined
  } catch {
    return undefined
  }
}

let writes = 0

export async function writeBig(key: string, value: unknown) {
  const d = await db()
  if (!d) return
  try {
    const store = d.transaction(STORE, 'readwrite').objectStore(STORE)
    await done(store.put({ key, value, at: Date.now() } satisfies Row))
    // 隔一阵清一次超出条数的：按最后写入时间，最旧的先走
    if (++writes % 10 === 1) await trim(d)
  } catch {
    /* 配额满了：这次不缓存 */
  }
}

async function trim(d: IDBDatabase) {
  const store = d.transaction(STORE, 'readwrite').objectStore(STORE)
  const n = (await done(store.count())) ?? 0
  if (n <= MAX_BIG) return
  let extra = n - MAX_BIG
  await new Promise<void>((resolve) => {
    const cur = store.index('at').openCursor()
    cur.onsuccess = () => {
      const c = cur.result
      if (!c || extra-- <= 0) return resolve()
      c.delete()
      c.continue()
    }
    cur.onerror = () => resolve()
  })
}

// clearCache：退出登录时调
export async function clearCache() {
  try {
    for (const k of Object.keys(localStorage)) if (k.startsWith(PREFIX)) localStorage.removeItem(k)
  } catch {
    /* 没有 localStorage */
  }
  const d = await db()
  if (!d) return
  try {
    await done(d.transaction(STORE, 'readwrite').objectStore(STORE).clear())
  } catch {
    /* 清不掉也不影响退出 */
  }
}
