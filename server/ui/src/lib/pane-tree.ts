// 分栏的布局树：只有数据和纯函数，不碰页面、不碰存储（那些在 lib/panes.ts）。
// 一个节点要么是一栏（Leaf），要么是一排（row，左右排）/ 一列（col，上下排）子节点，各占的份额加起来是 1。
// 同方向的不嵌套：在一排里再往右拆是多一个兄弟，不是套一层 —— 拖中间那条线只动它两边的两栏。
// 一排里本来是平分的，添一栏、去一栏以后还是平分（三栏并排是三等分，不是 ½ ¼ ¼）；手动拖过宽窄的，就只动被拆、被关的那一栏和它旁边的

export type Dir = 'row' | 'col'
export type Side = 'left' | 'right' | 'up' | 'down'
export type Leaf = { pane: string }
export type Split = { dir: Dir; kids: Node[]; sizes: number[] }
export type Node = Leaf | Split
// 位置和大小，都是占整个分栏区的比例（0–1）
export type Rect = { x: number; y: number; w: number; h: number }

export const isLeaf = (n: Node): n is Leaf => 'pane' in n
export const dirOf = (s: Side): Dir => (s === 'left' || s === 'right' ? 'row' : 'col')
const before = (s: Side) => s === 'left' || s === 'up'
const even = (sizes: number[]) => sizes.every((s) => Math.abs(s - sizes[0]) < 0.005)

export function leaves(n: Node): string[] {
  return isLeaf(n) ? [n.pane] : n.kids.flatMap(leaves)
}

// 份额加起来回到 1（拖、拆、关多了会有浮点误差）；只剩一个孩子的收掉；孩子和自己同方向的并上来
function tidy(n: Split): Node {
  const kids: Node[] = []
  const sizes: number[] = []
  n.kids.forEach((k, i) => {
    if (!isLeaf(k) && k.dir === n.dir) {
      kids.push(...k.kids)
      sizes.push(...k.sizes.map((s) => s * n.sizes[i]))
    } else {
      kids.push(k)
      sizes.push(n.sizes[i])
    }
  })
  if (kids.length === 1) return kids[0]
  const sum = sizes.reduce((a, b) => a + b, 0) || 1
  return { dir: n.dir, kids, sizes: sizes.map((s) => s / sum) }
}

// 在 target 那一栏的某一侧放进一栏 pane：那一排本来平分的就重新平分，不然两栏平分 target 原来的地方
export function insert(root: Node, target: string, side: Side, pane: string): Node {
  const dir = dirOf(side)
  const go = (n: Node): Node => {
    if (isLeaf(n)) {
      if (n.pane !== target) return n
      return { dir, kids: before(side) ? [{ pane }, n] : [n, { pane }], sizes: [0.5, 0.5] }
    }
    const i = n.kids.findIndex((k) => isLeaf(k) && k.pane === target)
    if (i < 0 || n.dir !== dir) return { ...n, kids: n.kids.map(go) }
    const at = before(side) ? i : i + 1
    const kids = [...n.kids]
    kids.splice(at, 0, { pane })
    if (even(n.sizes)) return { ...n, kids, sizes: kids.map(() => 1 / kids.length) }
    const sizes = [...n.sizes]
    sizes[i] /= 2
    sizes.splice(at, 0, sizes[i])
    return { ...n, kids, sizes }
  }
  return go(root)
}

// 照上面的办法放进去以后，新的那一栏在拆的方向上有多大（占整个区的比例）：够不够放，放之前先问
export function sizeAfterInsert(root: Node, target: string, side: Side): number {
  const dir = dirOf(side)
  const along = (r: Rect) => (dir === 'row' ? r.w : r.h)
  let found = 0
  const walk = (n: Node, r: Rect) => {
    if (isLeaf(n)) {
      if (n.pane === target) found = along(r) / 2 // 根就是它，或者它爹是另一个方向的
      return
    }
    const i = n.kids.findIndex((k) => isLeaf(k) && k.pane === target)
    if (i >= 0 && n.dir === dir) found = even(n.sizes) ? along(r) / (n.kids.length + 1) : (along(r) * n.sizes[i]) / 2
    else eachKid(n, r, walk)
  }
  walk(root, { x: 0, y: 0, w: 1, h: 1 })
  return found
}

// 拿掉一栏：那一排本来平分的，剩下的接着平分；不然腾出来的地方给它前面那个兄弟（它是第一个就给后面的）。
// 最后一栏拿掉了返回 null
export function remove(root: Node, pane: string): Node | null {
  if (isLeaf(root)) return root.pane === pane ? null : root
  const kids: Node[] = []
  const sizes: number[] = []
  let freed = 0
  let at = -1
  root.kids.forEach((k, i) => {
    const r = remove(k, pane)
    if (r) {
      kids.push(r)
      sizes.push(root.sizes[i])
    } else {
      freed = root.sizes[i]
      at = kids.length
    }
  })
  if (!kids.length) return null
  if (at >= 0 && even(root.sizes)) sizes.fill(1 / kids.length)
  else if (at >= 0) sizes[Math.max(0, at - 1)] += freed
  return tidy({ dir: root.dir, kids, sizes })
}

// 把 pane 那一栏换成另一栏（别的不动）
export function swapIn(root: Node, pane: string, to: string): Node {
  if (isLeaf(root)) return root.pane === pane ? { pane: to } : root
  return { ...root, kids: root.kids.map((k) => swapIn(k, pane, to)) }
}

// 一个节点的孩子各自在哪
function eachKid(n: Split, r: Rect, f: (k: Node, r: Rect, i: number) => void) {
  let o = 0
  n.kids.forEach((k, i) => {
    const s = n.sizes[i]
    f(k, n.dir === 'row' ? { x: r.x + o * r.w, y: r.y, w: s * r.w, h: r.h } : { x: r.x, y: r.y + o * r.h, w: r.w, h: s * r.h }, i)
    o += s
  })
}

export function rects(root: Node): Map<string, Rect> {
  const out = new Map<string, Rect>()
  const walk = (n: Node, r: Rect) => {
    if (isLeaf(n)) out.set(n.pane, r)
    else eachKid(n, r, walk)
  }
  walk(root, { x: 0, y: 0, w: 1, h: 1 })
  return out
}

// 两栏之间的那条线。path + index：是哪个节点里第 index 和 index+1 个孩子之间；
// at 是线的位置、from / to 是它能到的两头（两边那两个孩子的外沿）、span 是那个节点在这个方向上有多长 —— 都是占整个区的比例；
// rect 是那个节点自己的位置（线在另一个方向上从哪到哪）
export type Divider = { path: number[]; index: number; dir: Dir; at: number; from: number; to: number; span: number; rect: Rect }

export function dividers(root: Node): Divider[] {
  const out: Divider[] = []
  const walk = (n: Node, r: Rect, path: number[]) => {
    if (isLeaf(n)) return
    const row = n.dir === 'row'
    const start = row ? r.x : r.y
    const span = row ? r.w : r.h
    let o = 0
    n.kids.forEach((k, i) => {
      const s = n.sizes[i]
      walk(k, row ? { x: r.x + o * r.w, y: r.y, w: s * r.w, h: r.h } : { x: r.x, y: r.y + o * r.h, w: r.w, h: s * r.h }, [...path, i])
      if (i < n.kids.length - 1) {
        out.push({ path, index: i, dir: n.dir, at: start + (o + s) * span, from: start + o * span, to: start + (o + s + n.sizes[i + 1]) * span, span, rect: r })
      }
      o += s
    })
  }
  walk(root, { x: 0, y: 0, w: 1, h: 1 }, [])
  return out
}

// 把那条线挪到 at（占整个区的比例）：只动它两边的两个孩子，别的不变
export function moveDivider(root: Node, d: Pick<Divider, 'path' | 'index' | 'from' | 'span'>, at: number): Node {
  const go = (n: Node, path: number[]): Node => {
    if (isLeaf(n)) return n
    if (path.length) return { ...n, kids: n.kids.map((k, i) => (i === path[0] ? go(k, path.slice(1)) : k)) }
    const both = n.sizes[d.index] + n.sizes[d.index + 1]
    const size = Math.min(both, Math.max(0, (at - d.from) / d.span))
    const sizes = [...n.sizes]
    sizes[d.index] = size
    sizes[d.index + 1] = both - size
    return { ...n, sizes }
  }
  return go(root, d.path)
}

const EPS = 1e-6

// 某一侧紧挨着的那些栏，挨得多的在前（上下 / 左右重叠得多的）
export function neighbors(root: Node, pane: string, side: Side): string[] {
  const rs = rects(root)
  const me = rs.get(pane)
  if (!me) return []
  const row = dirOf(side) === 'row'
  const edge = side === 'left' ? me.x : side === 'right' ? me.x + me.w : side === 'up' ? me.y : me.y + me.h
  const found: [string, number][] = []
  for (const [id, r] of rs) {
    if (id === pane) continue
    const theirs = side === 'left' ? r.x + r.w : side === 'right' ? r.x : side === 'up' ? r.y + r.h : r.y
    if (Math.abs(theirs - edge) > EPS) continue
    const overlap = row ? Math.min(me.y + me.h, r.y + r.h) - Math.max(me.y, r.y) : Math.min(me.x + me.w, r.x + r.w) - Math.max(me.x, r.x)
    if (overlap > EPS) found.push([id, overlap])
  }
  return found.sort((a, b) => b[1] - a[1]).map(([id]) => id)
}

// 存在浏览器里的布局读回来时验一下：形状对、份额是正数、每一栏只出现一次
export function validTree(n: unknown, seen = new Set<string>()): n is Node {
  if (!n || typeof n !== 'object') return false
  const o = n as Record<string, unknown>
  if (typeof o.pane === 'string') {
    if (seen.has(o.pane)) return false
    seen.add(o.pane)
    return true
  }
  if (o.dir !== 'row' && o.dir !== 'col') return false
  if (!Array.isArray(o.kids) || !Array.isArray(o.sizes) || o.kids.length < 2 || o.kids.length !== o.sizes.length) return false
  if (!o.sizes.every((s) => typeof s === 'number' && s > 0 && s <= 1)) return false
  return o.kids.every((k) => validTree(k, seen))
}
