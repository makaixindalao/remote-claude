import { useSyncExternalStore } from 'react'
import { paneFocus, usePane } from '@/lib/panes'
import type { ToolDetails } from '@/lib/tool-details'

// 右侧面板里打开的东西：一个文件，或者改动（diff）。消息里的文件名、工具卡片里的路径点一下就调 openFile，
// 每轮末尾的改动卡片点一下调 openDiff。面板在会话记录页里按那一页的工作目录去解析相对路径。
// 分着栏（lib/panes.ts）的时候每一栏各有各的：点的是哪一栏里的文件名，那一栏先成了当前栏，所以开在当前栏里

// 一轮对话里改过的一个文件：路径是工具给的（一般是绝对路径），行数是这一轮里几次改动加起来的
export type TurnChange = { path: string; add: number; del: number; status?: string; tools: string[] }

export type DiffTarget = {
  turn: TurnChange[] // 这一轮改了的文件
  focus?: string // 点的是哪个文件：展开它、滚过去
  tools?: ToolDetails // 按工具 id 取带 hunks 的 diff
}

export type Panel = { kind: 'file'; path: string; line?: number } | ({ kind: 'diff'; seq: number } & DiffTarget) | null

const panels = new Map<string, Panel>() // 每一栏开着什么，没开的不在里面
let seq = 0
const subs = new Set<() => void>()
const emit = () => subs.forEach((f) => f())

// 「a/b.go:42」「a/b.go:42-50」「a/b.go#L42-L50」「file:///a/b.go#L42」都认，跳到起始行
export function openFile(ref: string) {
  let s = ref.trim()
  if (/^file:\/\//i.test(s)) {
    s = s.replace(/^file:\/\/(?:localhost)?/i, '')
    try {
      s = decodeURIComponent(s)
    } catch {
      /* 保留原串 */
    }
  }
  s = s.replace(/^\/(?=[A-Za-z]:[\\/])/, '') // file:///C:/a → C:/a
  const m = /^(.*?)(?::(\d+)(?:-\d+)?|#L?(\d+)(?:-L?\d+)?)?$/i.exec(s)
  const lineStr = m?.[2] ?? m?.[3]
  panels.set(paneFocus(), { kind: 'file', path: m?.[1] || s, line: lineStr ? Number(lineStr) : undefined })
  emit()
}

// seq 每次都变：再点一次同一张卡片也会重新拉工作区的 diff
export function openDiff(target: DiffTarget) {
  panels.set(paneFocus(), { kind: 'diff', seq: ++seq, ...target })
  emit()
}

// 收起当前栏的（面板上的关闭按钮、切右侧终端）
export function closePanel() {
  closePanelOf(paneFocus())
}

// 收起某一栏的：那一栏换了页面、关掉了（components/panes.tsx）
export function closePanelOf(pane: string) {
  if (panels.delete(pane)) emit()
}

export function usePanel() {
  const { id } = usePane()
  return useSyncExternalStore(
    (cb) => {
      subs.add(cb)
      return () => subs.delete(cb)
    },
    () => panels.get(id || paneFocus()) ?? null,
  )
}
