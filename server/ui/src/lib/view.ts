import { useSyncExternalStore } from 'react'

// 页面右上角那几个开关：思考过程展开、工具调用三档、右侧终端面板，外加拖出来的两个宽度（右半屏、侧栏）。全局记住（这个浏览器里）

// merged：连续的工具调用合成一行摘要（「运行了 4 个命令」）；compact：摘要点开的样子，一个调用一行、参数和输出收着
// （点开单个调用时输出截短）；expanded：每个调用都展开，输出全部显示
export type ToolMode = 'merged' | 'compact' | 'expanded'
// panelWidth：右半屏（终端 / 文件 / diff）占整行的比例，拖它左边那条线调
// sidebarWidth：侧栏的宽度（px），拖它右边那条线调（components/sidebar-resizer.tsx）
export type ViewPrefs = { thinking: boolean; tools: ToolMode; terminal: boolean; panelWidth: number; sidebarWidth: number }

const KEY = 'rcweb.view'
export const PANEL_MIN = 0.2
export const PANEL_MAX = 0.8
// 侧栏：默认 17rem；窄到 15rem 每行还放得下状态、名称和行尾的按钮，宽到 30rem 再长的名称也够了
export const SIDEBAR_DEFAULT = 272
export const SIDEBAR_MIN = 240
export const SIDEBAR_MAX = 480
const DEFAULTS: ViewPrefs = { thinking: false, tools: 'merged', terminal: false, panelWidth: 0.5, sidebarWidth: SIDEBAR_DEFAULT }
const MODES: ToolMode[] = ['merged', 'compact', 'expanded']

let state: ViewPrefs = (() => {
  try {
    const v = { ...DEFAULTS, ...JSON.parse(localStorage.getItem(KEY) ?? '{}') }
    if (!MODES.includes(v.tools)) v.tools = DEFAULTS.tools // 老版本存的 collapsed
    if (!(v.panelWidth >= PANEL_MIN && v.panelWidth <= PANEL_MAX)) v.panelWidth = DEFAULTS.panelWidth
    if (!(v.sidebarWidth >= SIDEBAR_MIN && v.sidebarWidth <= SIDEBAR_MAX)) v.sidebarWidth = DEFAULTS.sidebarWidth
    return v
  } catch {
    return DEFAULTS
  }
})()
const subs = new Set<() => void>()

// 不在组件里的（后台预取）直接读
export const getView = () => state

export function setView(patch: Partial<ViewPrefs>) {
  state = { ...state, ...patch }
  try {
    localStorage.setItem(KEY, JSON.stringify(state))
  } catch {
    /* 记不住而已 */
  }
  subs.forEach((f) => f())
}

export function useView() {
  return useSyncExternalStore(
    (cb) => {
      subs.add(cb)
      return () => subs.delete(cb)
    },
    () => state,
  )
}
