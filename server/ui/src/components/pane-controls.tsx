import { inDir } from '@/lib/path'
import { useCallback, useRef } from 'react'
import { Maximize2Icon, Minimize2Icon, SquareSplitHorizontalIcon, SquareSplitVerticalIcon, XIcon } from 'lucide-react'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuShortcut, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { useData } from '@/hooks/use-data'
import type { Project, TmuxSession } from '@/lib/api'
import { isMac } from '@/lib/format'
import { dirOf, type Side } from '@/lib/pane-tree'
import { closePane, enterPane, paneFocus, paneHash, panePicked, splitPane, toggleZoom, usePane, usePanes } from '@/lib/panes'
import { href, parseHash } from '@/lib/route'
import { cn } from '@/lib/utils'

// 分栏的快捷键和页头里那两个按钮（布局本身在 lib/panes.ts，画出来在 components/panes.tsx）。
// 快捷键照 ghostty 的习惯，避开浏览器自己留着不给页面的那几个（⌘W / Ctrl+W 关标签页、⌘⌥←→ 换标签页）：
//   向右拆      ⌘D        Ctrl+D          新的一栏是同一个项目的「新对话」
//   向下拆      ⇧⌘D       Ctrl+Shift+D
//   换一栏      ⌃⌥方向键   Ctrl+Alt+方向键  （Mac 上 ⌘⌥方向键也行，浏览器放得过来的那几个）
//   放大 / 还原  ⇧⌘↩       Ctrl+Shift+Enter
//   关掉这一栏   ⌃⇧W       Ctrl+Alt+W      （Mac 上 ⌃⌥W 也行；别的系统 Ctrl+Shift+W 是关整个浏览器窗口，不碰）
// Mac 上 Ctrl+D / Ctrl+Shift+D 也认。只有一处让开：焦点在终端里时 Ctrl+D 是 EOF（退出 shell、退出 claude），留给终端

export type PaneAction = 'split-right' | 'split-down' | 'close' | 'zoom' | `focus-${Side}`

const ARROWS: Record<string, Side> = { ArrowLeft: 'left', ArrowRight: 'right', ArrowUp: 'up', ArrowDown: 'down' }

export function paneKey(e: KeyboardEvent, mac = isMac()): PaneAction | undefined {
  // 输入法选词中；AltGr（Windows 上报成 Ctrl+Alt）是在打字符
  if (e.isComposing || e.keyCode === 229 || e.getModifierState('AltGraph')) return
  const ctrl = e.ctrlKey && !e.metaKey
  const cmd = mac && e.metaKey && !e.ctrlKey
  if (!ctrl && !cmd) return
  // 按着 Option 时 key 是打出来的符号（⌥W 是 ∑），这时候看是哪个键
  const letter = /^[a-z]$/i.test(e.key) ? e.key.toLowerCase() : e.code.startsWith('Key') ? e.code.slice(3).toLowerCase() : ''
  if (letter === 'd' && !e.altKey) {
    if (ctrl && !e.shiftKey && (e.target as Element | null)?.closest?.('.xterm')) return
    return e.shiftKey ? 'split-down' : 'split-right'
  }
  const side = ARROWS[e.key]
  if (side && e.altKey && !e.shiftKey) return `focus-${side}`
  if (e.key === 'Enter' && e.shiftKey && !e.altKey) return 'zoom'
  if (letter === 'w' && ctrl && (mac ? e.altKey !== e.shiftKey : e.altKey && !e.shiftKey)) return 'close'
}

const MAC = isMac()
export const paneKeyLabel = MAC
  ? { right: '⌘D', down: '⇧⌘D', zoom: '⇧⌘↩', close: '⌃⇧W', focus: '⌃⌥ 方向键' }
  : { right: 'Ctrl+D', down: 'Ctrl+Shift+D', zoom: 'Ctrl+Shift+Enter', close: 'Ctrl+Alt+W', focus: 'Ctrl+Alt+方向键' }

// 一栏开着的那一页是哪个项目的：新拆出来的那一栏沿用
function projectOf(id: string, hash: string, tmux: TmuxSession[], projects: Project[]) {
  // 在跑的会话只知道它的目录：归哪个项目按目录算，嵌套的归里面那个
  const byPath = (path?: string) =>
    path ? projects.filter((p) => inDir(p.path, path)).sort((a, b) => b.path.length - a.path.length)[0]?.name : undefined
  const r = parseHash(hash)
  switch (r.name) {
    case 'new':
      return panePicked(id) ?? r.project
    case 'project':
    case 'session':
      return r.project
    case 'chat':
      return byPath(tmux.find((t) => t.name === r.id)?.path)
    case 'term':
      return r.project ?? byPath(tmux.find((t) => t.name === r.session)?.path)
  }
}

// 往某一侧拆出新的一栏（默认拆当前栏）：开的是同一个项目的「新对话」，空白的，打字就能开始
export function useSplitNew() {
  const { tmux, projects } = useData()
  const data = useRef({ tmux, projects })
  data.current = { tmux, projects }
  return useCallback((side: Side, id = paneFocus()) => {
    const hash = paneHash(id)
    if (hash === undefined) return
    const project = projectOf(id, hash, data.current.tmux, data.current.projects)
    if (!splitPane(id, side, href.newSession(project))) toast.info(dirOf(side) === 'row' ? '这一栏不够宽，没法再往旁边拆了' : '这一栏不够高，没法再往下拆了')
  }, [])
}

// 页头最右边：分栏菜单（向右 / 向下拆，分着栏时多出放大和关闭），分着栏时再加一个直接关掉这一栏的 ✕。
// 手机上不分栏，这些不出现；这一栏窄的时候菜单按钮也让出位置（快捷键、拖动照常能用），✕ 留着
export function PaneControls() {
  const pane = usePane()
  const { zoom } = usePanes()
  const splitNew = useSplitNew()
  // 菜单里拆了一栏：菜单收起时别把焦点还给这个按钮 —— 它在原来那一栏里，一还回去当前栏又跳回来了
  const split = useRef(false)
  const splitTo = (side: Side) => {
    split.current = true
    splitNew(side, pane.id)
  }
  const close = () => closePane(pane.id) && enterPane(paneFocus())
  if (!pane.id) return null
  return (
    <div className="flex shrink-0 items-center gap-0.5 max-md:hidden">
      <DropdownMenu>
        <Tooltip>
          <TooltipTrigger asChild>
            <DropdownMenuTrigger asChild>
              <Button variant="ghost" size="icon-sm" className="hidden text-muted-foreground @md/header:inline-flex" aria-label="分栏">
                <SquareSplitHorizontalIcon />
              </Button>
            </DropdownMenuTrigger>
          </TooltipTrigger>
          <TooltipContent>分栏</TooltipContent>
        </Tooltip>
        <DropdownMenuContent
          align="end"
          className="w-64"
          onCloseAutoFocus={(e) => {
            if (!split.current) return
            split.current = false
            e.preventDefault()
            enterPane(paneFocus())
          }}
        >
          <DropdownMenuItem onClick={() => splitTo('right')}>
            <SquareSplitHorizontalIcon /> 向右拆分
            <Keys>{paneKeyLabel.right}</Keys>
          </DropdownMenuItem>
          <DropdownMenuItem onClick={() => splitTo('down')}>
            <SquareSplitVerticalIcon /> 向下拆分
            <Keys>{paneKeyLabel.down}</Keys>
          </DropdownMenuItem>
          {pane.split && (
            <>
              <DropdownMenuSeparator />
              <DropdownMenuItem onClick={toggleZoom}>
                {zoom ? <Minimize2Icon /> : <Maximize2Icon />} {zoom ? '还原分栏' : '放大这一栏'}
                <Keys>{paneKeyLabel.zoom}</Keys>
              </DropdownMenuItem>
              <DropdownMenuItem onClick={close}>
                <XIcon /> 关闭这一栏
                <Keys>{paneKeyLabel.close}</Keys>
              </DropdownMenuItem>
            </>
          )}
          <DropdownMenuSeparator />
          <p className="px-2.5 pt-1 pb-1.5 text-xs leading-relaxed text-muted-foreground">
            {pane.split ? `换一栏：${paneKeyLabel.focus}。拖页头能把这一栏挪到别处。` : '把侧栏里的对话拖到页面的一边，也能拆到那一侧。'}
          </p>
        </DropdownMenuContent>
      </DropdownMenu>
      {pane.split && zoom && (
        <Tooltip>
          <TooltipTrigger asChild>
            {/* 放大着的时候别的栏看不见：留一个一直亮着的按钮，知道它们还在、点一下回来 */}
            <Button
              variant="ghost"
              size="icon-sm"
              className="bg-primary/10 text-primary ring-1 ring-primary/40 ring-inset hover:bg-primary/15 hover:text-primary dark:bg-primary/20 dark:hover:bg-primary/25"
              aria-label="还原分栏"
              onClick={toggleZoom}
            >
              <Minimize2Icon />
            </Button>
          </TooltipTrigger>
          <TooltipContent>还原分栏（{paneKeyLabel.zoom}）</TooltipContent>
        </Tooltip>
      )}
      {pane.split && (
        <Tooltip>
          <TooltipTrigger asChild>
            <Button variant="ghost" size="icon-sm" className="text-muted-foreground" aria-label="关闭这一栏" onClick={close}>
              <XIcon />
            </Button>
          </TooltipTrigger>
          <TooltipContent>关闭这一栏（{paneKeyLabel.close}）</TooltipContent>
        </Tooltip>
      )}
    </div>
  )
}

// 菜单项右边的快捷键。⌘⇧ 这些符号挨着摆要松一点，Ctrl+Shift+D 这种不用
function Keys({ children }: { children: string }) {
  return <DropdownMenuShortcut className={cn(!MAC && 'tracking-normal')}>{children}</DropdownMenuShortcut>
}
