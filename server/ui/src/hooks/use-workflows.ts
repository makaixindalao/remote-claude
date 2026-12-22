import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { toast } from 'sonner'
import { confirm } from '@/components/confirm'
import { wsURL } from '@/lib/api'
import { isTaskArchived, workflowApi, type WorkflowEvent, type WorkflowMsg, type WorkflowTask, type WorkflowTaskSummary } from '@/lib/workflow'

const QUIESCENT_STATUSES = new Set([
  'completed',
  'cancelled',
  'failed',
  'paused',
  'awaiting_confirm',
  'awaiting_plan_approval',
  'awaiting_merge',
])

export async function archiveWorkflowTask(
  task: Pick<WorkflowTaskSummary, 'id' | 'title' | 'status'>,
  archived: boolean,
): Promise<WorkflowTask | null> {
  const wasActive = !QUIESCENT_STATUSES.has(task.status)
  try {
    const updated = await workflowApi.archive(task.id, archived)
    if (archived) {
      toast.success(updated.status === 'paused' && wasActive ? '已归档并暂停' : '已归档', {
        description: task.title,
        action: { label: '撤销', onClick: () => void archiveWorkflowTask(updated, false) },
      })
    } else {
      toast.success('已取消归档', {
        description:
          updated.status === 'paused' && updated.waitingReason?.includes('归档')
            ? '已恢复至暂停态，打开任务点击「继续」可恢复执行'
            : task.title,
      })
    }
    return updated
  } catch (e) {
    toast.error(e instanceof Error ? e.message : String(e))
    return null
  }
}

export async function deleteWorkflowTask(task: Pick<WorkflowTaskSummary, 'id' | 'title'>): Promise<boolean> {
  const ok = await confirm({
    title: '删除编排任务并清理分支？',
    subject: task.title,
    description: '将删除任务状态记录以及该任务专属的临时 worktree 和 wf/* 分支（不会触及主线代码）。',
    action: '删除任务',
    destructive: true,
  })
  if (!ok) return false
  try {
    const res = await workflowApi.remove(task.id, true)
    if (res.cleanupWarning) {
      toast.warning('已删除任务记录，但部分临时分支清理失败', { description: res.cleanupWarning })
    } else {
      toast.success('已删除任务')
    }
    return true
  } catch (e) {
    toast.error(e instanceof Error ? e.message : String(e))
    return false
  }
}

// 订阅全局工作流摘要列表（L1 总览、L2 项目页、侧边栏共用单一 WebSocket）
export function useWorkflowList(project = '') {
  const [tasks, setTasks] = useState<WorkflowTaskSummary[]>([])
  const [loaded, setLoaded] = useState(false)
  const [error, setError] = useState('')

  const refresh = useCallback(async () => {
    try {
      const res = await workflowApi.list(project)
      setTasks(res.tasks ?? [])
      setLoaded(true)
      setError('')
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e))
      setLoaded(true)
    }
  }, [project])

  useEffect(() => {
    let alive = true
    let ws: WebSocket | null = null
    let timer: number | undefined
    let backoff = 1000

    void refresh()

    const connect = () => {
      if (!alive) return
      try {
        ws = new WebSocket(wsURL('/ws/workflows'))
      } catch {
        return
      }
      ws.onopen = () => {
        backoff = 1000
      }
      ws.onmessage = (e) => {
        if (!alive) return
        try {
          const ev = JSON.parse(e.data as string) as WorkflowEvent
          if (ev.kind === 'snapshot') {
            const list = ((ev.payload as { tasks?: WorkflowTaskSummary[] })?.tasks ?? []).filter((t) => !project || t.project === project)
            setTasks(list)
            setLoaded(true)
          } else if (ev.kind === 'task.updated') {
            const sum = (ev.payload as { summary?: WorkflowTaskSummary })?.summary
            if (!sum) return
            if (project && sum.project !== project) return
            setTasks((prev) => {
              const idx = prev.findIndex((x) => x.id === sum.id)
              if (idx >= 0) {
                const next = prev.slice()
                next[idx] = sum
                return next.sort((a, b) => b.updatedAt - a.updatedAt)
              }
              return [sum, ...prev]
            })
          } else if (ev.kind === 'task.deleted') {
            const delId = (ev.payload as { id?: string })?.id || ev.taskId
            setTasks((prev) => prev.filter((x) => x.id !== delId))
          }
        } catch {
          /* ignore malformed frame */
        }
      }
      ws.onclose = () => {
        if (!alive) return
        timer = window.setTimeout(() => {
          backoff = Math.min(backoff * 1.8, 12000)
          connect()
        }, backoff)
      }
    }
    connect()

    return () => {
      alive = false
      if (timer) window.clearTimeout(timer)
      ws?.close()
    }
  }, [project, refresh])

  const activeTasks = useMemo(() => tasks.filter((t) => !isTaskArchived(t)), [tasks])
  const archivedTasks = useMemo(() => tasks.filter(isTaskArchived), [tasks])

  return { tasks, activeTasks, archivedTasks, loaded, error, refresh }
}

// 订阅单个任务的完整快照与实时流式消息增量（L3 任务工作台）
export function useWorkflowTask(taskId: string) {
  const [task, setTaskState] = useState<WorkflowTask | null>(null)
  const [conn, setConn] = useState<'connecting' | 'open' | 'closed'>('connecting')
  const [error, setError] = useState('')
  const taskIdRef = useRef(taskId)
  taskIdRef.current = taskId

  // 版本单调（含业务控制 version 与运行态 metaVersion）与跨任务隔离保护：拒绝旧任务或旧快照覆盖当前状态
  const setTask = useCallback((next: WorkflowTask | null | ((prev: WorkflowTask | null) => WorkflowTask | null)) => {
    setTaskState((prev) => {
      const resolved = typeof next === 'function' ? next(prev) : next
      if (!resolved) return resolved
      if (resolved.id !== taskIdRef.current) return prev
      if (prev && resolved.id === prev.id) {
        if (resolved.version < prev.version) return prev
        if (resolved.version === prev.version && (resolved.metaVersion ?? 0) < (prev.metaVersion ?? 0)) return prev
      }
      return resolved
    })
  }, [])

  const refresh = useCallback(async () => {
    const reqId = taskId
    try {
      const t = await workflowApi.get(reqId)
      if (taskIdRef.current === reqId) {
        setTask(t)
        setError('')
      }
    } catch (e) {
      if (taskIdRef.current === reqId) setError(e instanceof Error ? e.message : String(e))
    }
  }, [taskId, setTask])

  useEffect(() => {
    let alive = true
    let deleted = false
    let ws: WebSocket | null = null
    let timer: number | undefined
    let backoff = 1000
    let deltaFrame = 0
    let pendingDeltas = new Map<string, { ch: string; id: string; delta: string }>()

    const cancelDeltaFrame = () => {
      if (deltaFrame) {
        window.cancelAnimationFrame(deltaFrame)
        deltaFrame = 0
      }
    }

    const flushDeltas = () => {
      cancelDeltaFrame()
      if (!alive || pendingDeltas.size === 0) {
        pendingDeltas.clear()
        return
      }
      const batch = [...pendingDeltas.values()]
      pendingDeltas = new Map()
      setTaskState((prev) => {
        if (!prev) return prev
        let nextMsgs: Record<string, WorkflowMsg[]> | null = null
        for (const { ch, id, delta } of batch) {
          const baseMsgs: Record<string, WorkflowMsg[]> = nextMsgs ?? prev.messages ?? {}
          const list = baseMsgs[ch]
          if (!list?.length) continue
          const idx = list.findIndex((m) => m.id === id)
          if (idx < 0) continue
          const nextList = list.slice()
          nextList[idx] = { ...nextList[idx], text: nextList[idx].text + delta }
          nextMsgs = { ...baseMsgs, [ch]: nextList }
        }
        return nextMsgs ? { ...prev, messages: nextMsgs } : prev
      })
    }

    setTaskState(null)
    setError('')
    setConn('connecting')
    void refresh()

    const connect = () => {
      if (!alive || deleted) return
      try {
        ws = new WebSocket(wsURL(`/ws/workflows?taskId=${encodeURIComponent(taskId)}`))
      } catch {
        return
      }
      ws.onopen = () => {
        if (!alive) return
        backoff = 1000
        setConn('open')
      }
      ws.onmessage = (e) => {
        if (!alive) return
        try {
          const ev = JSON.parse(e.data as string) as WorkflowEvent
          if (ev.kind === 'snapshot' || ev.kind === 'task.updated') {
            const next = (ev.payload as { task?: WorkflowTask })?.task
            if (next) {
              cancelDeltaFrame()
              pendingDeltas.clear()
              setTask(next)
              setError('')
            }
          } else if (ev.kind === 'task.deleted') {
            cancelDeltaFrame()
            pendingDeltas.clear()
            deleted = true
            setTaskState(null)
            setError('该工作流任务已被删除')
            setConn('closed')
            ws?.close()
          } else if (ev.kind === 'msg.append' && ev.channel) {
            flushDeltas()
            const msg = ev.payload as WorkflowMsg
            const ch = ev.channel
            setTaskState((prev) => {
              if (!prev) return prev
              const list = prev.messages?.[ch] ?? []
              if (list.some((m) => m.id === msg.id)) return prev
              return { ...prev, messages: { ...prev.messages, [ch]: [...list, msg] } }
            })
          } else if (ev.kind === 'msg.delta' && ev.channel) {
            const { id, delta } = ev.payload as { id: string; delta: string }
            const ch = ev.channel
            const key = `${ch}\0${id}`
            const cur = pendingDeltas.get(key)
            if (cur) cur.delta += delta
            else pendingDeltas.set(key, { ch, id, delta })
            if (!deltaFrame) {
              deltaFrame = window.requestAnimationFrame(flushDeltas)
            }
          } else if (ev.kind === 'msg.done' && ev.channel) {
            flushDeltas()
            const { id } = ev.payload as { id: string }
            const ch = ev.channel
            setTaskState((prev) => {
              if (!prev) return prev
              const list = prev.messages?.[ch] ?? []
              const idx = list.findIndex((m) => m.id === id)
              if (idx < 0) return prev
              const nextList = list.slice()
              nextList[idx] = { ...nextList[idx], streaming: false }
              return { ...prev, messages: { ...prev.messages, [ch]: nextList } }
            })
          }
        } catch {
          /* ignore */
        }
      }
      ws.onclose = (ev) => {
        if (!alive) return
        flushDeltas()
        setConn('closed')
        if (deleted || ev.code === 4404) {
          deleted = true
          if (ev.code === 4404) {
            setTaskState(null)
            setError('没有这个工作流任务')
          }
          return
        }
        timer = window.setTimeout(() => {
          backoff = Math.min(backoff * 1.8, 12000)
          connect()
        }, backoff)
      }
    }
    connect()

    return () => {
      alive = false
      cancelDeltaFrame()
      pendingDeltas.clear()
      if (timer) window.clearTimeout(timer)
      ws?.close()
    }
  }, [taskId, refresh, setTask])

  return { task, setTask, conn, error, refresh }
}
