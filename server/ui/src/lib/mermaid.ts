import { loadMermaid } from '@/lib/highlight'

// mermaid 的图按页面自己的配色画（对话里的、右侧文件面板里渲染的 Markdown 都走这里）。
//
// 比过现成的美化方案：beautiful-mermaid 只认 6 种图、中文标签的状态图排得打结；mermaid 自带的 neo 主题是蓝紫描边，
// 和这套暖色对不上。所以还是官方 mermaid，用它唯一能调的 base 主题，把颜色从页面的 CSS 变量里取出来算一套：
// 节点是比卡片略深的暖灰，判断（菱形）和备注带一点陶土色，饼图 / 思维导图这类要分类的用页面上已有的那几个有含义的颜色。
// 换深浅色时已经画好的图跟着重画。

// 主题变量只认 #rrggbb（mermaid 要拿它算派生色），而页面的变量是 oklch：画到 1px 的 canvas 上再读回来
type RGB = [number, number, number]
let probe: CanvasRenderingContext2D | null = null
function token(name: string): RGB {
  probe ??= document.createElement('canvas').getContext('2d', { willReadFrequently: true })!
  const el = document.createElement('i')
  el.style.color = `var(${name})`
  document.body.append(el)
  const color = getComputedStyle(el).color
  el.remove()
  probe.clearRect(0, 0, 1, 1)
  probe.fillStyle = color
  probe.fillRect(0, 0, 1, 1)
  const [r, g, b] = probe.getImageData(0, 0, 1, 1).data
  return [r, g, b]
}
const hex = (c: RGB) => '#' + c.map((x) => Math.round(x).toString(16).padStart(2, '0')).join('')
// a 占 t 份，剩下的是 b
const mix = (a: RGB, b: RGB, t: number): RGB => [0, 1, 2].map((i) => a[i] * t + b[i] * (1 - t)) as RGB

// 分类色：饼图的扇区、思维导图的分支、时间线…… 冲淡了当底色，上面的字还是正文的颜色
const HUES = ['--primary', '--rc-tool-read', '--rc-done', '--rc-waiting', '--rc-mode-edits', '--rc-mode-plan', '--rc-tool-bash', '--rc-tool-mcp']

function theme(dark: boolean) {
  const card = token('--card')
  const fg = token('--foreground')
  const on = (name: string, t: number) => hex(mix(token(name), card, t))
  const ink = (t: number) => hex(mix(fg, card, t))
  const bg = hex(card)
  const text = hex(fg)
  const soft = ink(dark ? 0.09 : 0.055) // 节点的底
  const edge = ink(dark ? 0.34 : 0.3) // 节点的边
  const line = ink(dark ? 0.52 : 0.5) // 连线、箭头
  const faint = ink(dark ? 0.16 : 0.12) // 分组的边、网格
  const dim = ink(0.62) // 次要的字
  const stripe = ink(dark ? 0.05 : 0.03) // 隔行的底
  const accent = hex(token('--primary'))
  const accentSoft = on('--primary', dark ? 0.2 : 0.11)
  const accentEdge = on('--primary', dark ? 0.6 : 0.5)
  const fill = HUES.map((h) => on(h, dark ? 0.42 : 0.34))

  const v: Record<string, string | boolean> = {
    darkMode: dark,
    background: bg,
    fontSize: '14px',
    primaryColor: soft,
    primaryTextColor: text,
    primaryBorderColor: edge,
    secondaryColor: accentSoft,
    secondaryTextColor: text,
    secondaryBorderColor: accentEdge,
    tertiaryColor: stripe,
    tertiaryTextColor: text,
    tertiaryBorderColor: faint,
    lineColor: line,
    textColor: text,
    mainBkg: soft,
    nodeBorder: edge,
    nodeTextColor: text,
    clusterBkg: ink(dark ? 0.045 : 0.025),
    clusterBorder: faint,
    titleColor: dim,
    edgeLabelBackground: bg,
    // 时序图
    actorBkg: soft,
    actorBorder: edge,
    actorTextColor: text,
    actorLineColor: ink(0.26),
    signalColor: line,
    signalTextColor: text,
    sequenceNumberColor: bg,
    labelBoxBkgColor: soft,
    labelBoxBorderColor: edge,
    labelTextColor: text,
    loopTextColor: dim,
    noteBkgColor: accentSoft,
    noteBorderColor: accentEdge,
    noteTextColor: text,
    activationBkgColor: ink(dark ? 0.16 : 0.1),
    activationBorderColor: edge,
    // 状态图、类图、ER 图
    labelColor: text,
    altBackground: stripe,
    classText: text,
    attributeBackgroundColorOdd: bg,
    attributeBackgroundColorEven: stripe,
    // 甘特图
    sectionBkgColor: ink(dark ? 0.07 : 0.04),
    altSectionBkgColor: bg,
    sectionBkgColor2: ink(dark ? 0.07 : 0.04),
    taskBkgColor: on('--rc-tool-read', dark ? 0.42 : 0.34),
    taskBorderColor: on('--rc-tool-read', 0.7),
    taskTextColor: text,
    taskTextLightColor: text,
    taskTextDarkColor: text,
    taskTextOutsideColor: text,
    taskTextClickableColor: accent,
    activeTaskBkgColor: on('--primary', dark ? 0.45 : 0.36),
    activeTaskBorderColor: accentEdge,
    doneTaskBkgColor: ink(dark ? 0.2 : 0.13),
    doneTaskBorderColor: edge,
    critBkgColor: on('--rc-error', dark ? 0.45 : 0.36),
    critBorderColor: on('--rc-error', 0.7),
    gridColor: faint,
    todayLineColor: accent,
    // 饼图
    pieTitleTextColor: text,
    pieSectionTextColor: text,
    pieLegendTextColor: text,
    pieStrokeColor: bg,
    pieStrokeWidth: '2px',
    pieOuterStrokeColor: faint,
    pieOuterStrokeWidth: '1px',
    pieOpacity: '1',
    // 象限图
    quadrant1Fill: accentSoft,
    quadrant2Fill: soft,
    quadrant3Fill: bg,
    quadrant4Fill: soft,
    quadrant1TextFill: text,
    quadrant2TextFill: text,
    quadrant3TextFill: text,
    quadrant4TextFill: text,
    quadrantPointFill: accent,
    quadrantPointTextFill: text,
    quadrantTitleFill: text,
    quadrantXAxisTextFill: dim,
    quadrantYAxisTextFill: dim,
    quadrantInternalBorderStrokeFill: faint,
    quadrantExternalBorderStrokeFill: edge,
  }
  for (let i = 0; i < 12; i++) {
    const c = fill[i % fill.length]
    v[`pie${i + 1}`] = c
    v[`cScale${i}`] = c
    v[`cScaleLabel${i}`] = text
    v[`cScaleInv${i}`] = text
    v[`fillType${i}`] = c
    if (i < 8) {
      v[`git${i}`] = on(HUES[i], dark ? 0.8 : 0.85)
      v[`gitBranchLabel${i}`] = bg
    }
  }

  // 主题变量够不着的几处：直角改小圆角，判断（菱形）这类异形节点染一点主题色好找，分组用虚线框、标题别抢戏
  const themeCSS = `
    .node rect.basic, .node rect.label-container, .cluster rect, .statediagram-state rect.basic, .note rect, rect.actor, .labelBox, rect.note, .task { rx: 6px; ry: 6px; }
    .node polygon.label-container { fill: ${accentSoft}; stroke: ${accentEdge}; }
    .node .label-container, .node rect, .node circle, .node ellipse, .node polygon, .node path { stroke-width: 1.1px; }
    .cluster rect { stroke-dasharray: 4 3; }
    .cluster-label, .cluster .nodeLabel, .edgeLabel, .edgeLabel p { font-size: 12px; }
    .flowchart-link, .transition, .relation, .messageLine0, .messageLine1 { stroke-width: 1.25px; }
    .pieTitleText, .titleText, .ganttTitleText { font-weight: 600; font-size: 15px; }
    .mindmap-node .node-bkg { stroke: none; }
  `
  return { theme: 'base' as const, look: 'classic' as const, themeVariables: v, themeCSS }
}

const isDark = () => document.documentElement.classList.contains('dark')

let seq = 0
// 排着队画：mermaid 的配置是全局的一份，两处同时画会互相踩
let queue: Promise<void> = Promise.resolve()

async function draw(blocks: HTMLElement[]) {
  const live = blocks.filter((el) => el.isConnected)
  if (!live.length) return
  const mermaid = await loadMermaid()
  mermaid.initialize({
    startOnLoad: false,
    securityLevel: 'strict',
    fontFamily: 'inherit',
    suppressErrorRendering: true,
    ...theme(isDark()),
  })
  for (const el of live) {
    if (!el.isConnected) continue
    try {
      const { svg } = await mermaid.render(`rc-mermaid-${++seq}`, el.dataset.src ?? '')
      el.innerHTML = svg
      el.classList.add('rendered')
      // 图比面板宽时 mermaid 会一直缩到塞进去，字小到看不清：缩到六成为止，再窄就横着滚
      const pic = el.querySelector('svg')
      const natural = parseFloat(pic?.style.maxWidth ?? '')
      if (pic && natural > 0) pic.style.minWidth = `${Math.round(natural * 0.6)}px`
    } catch {
      // 语法不对就留着源码，底下提示一句
      if (!el.querySelector('.mermaid-error')) el.insertAdjacentHTML('beforeend', '<p class="mermaid-error">流程图语法有误，显示原文</p>')
    }
  }
}

// 把 root 里还没画的 ```mermaid 占位（lib/md.ts 的 codeBlock 产出）画成图
export function renderDiagrams(root: ParentNode) {
  const blocks = [...root.querySelectorAll<HTMLElement>('.mermaid-block:not([data-done])')]
  if (!blocks.length) return
  for (const el of blocks) {
    el.dataset.done = '1'
    // 文件面板那边过了一遍 DOMPurify，属性值里带「-->」的会被它整个拿掉（防注释逃逸），箭头正好中招：从里面的源码补回来
    el.dataset.src ??= el.querySelector('code')?.textContent ?? ''
  }
  watchTheme()
  queue = queue.then(() => draw(blocks)).catch(() => {})
}

// 深浅色一换（<html> 上的 class，next-themes 改的），页面上画好的图全部按新配色重画
let watching = false
function watchTheme() {
  if (watching) return
  watching = true
  let dark = isDark()
  new MutationObserver(() => {
    if (dark === isDark()) return
    dark = isDark()
    const drawn = [...document.querySelectorAll<HTMLElement>('.mermaid-block.rendered')]
    if (drawn.length) queue = queue.then(() => draw(drawn)).catch(() => {})
  }).observe(document.documentElement, { attributes: true, attributeFilter: ['class'] })
}
