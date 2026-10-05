import { useState } from 'react'
import { FolderIcon, PlayIcon } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { PageHeader } from '@/components/page-header'
import { StartComposer } from '@/components/start-composer'
import { useData } from '@/hooks/use-data'
import { agentLabel, type Agent } from '@/lib/agents'
import { loadAgent, loadProject, saveAgent, saveProject } from '@/lib/prefs'
import { href, navigate, randHex, termName, uuid4 } from '@/lib/route'
import { cn } from '@/lib/utils'

// 新对话：选项目。claude 是网页对话 —— 发出第一条消息就在 VPS 上新开一个 tmux 会话跑它（../../chat.go），
// 界面是对话，随时能切到同一个 TUI 的终端。codex / grok 没有网页对话，点「开始」直接进终端：
// grok 预先定好会话 ID（--session-id），tmux 名和「终端里继续」拼的一样（gk-<目录名>-<ID 前 8 位>）；
// codex 没有这个参数，名字后面接一段随机的

export function NewChatView({ project: initial }: { project?: string }) {
  const { projects, agents } = useData()
  // 隐藏了的项目不在下拉里，除非是点它的「新对话」进来的
  const usable = projects.filter((p) => p.exists && (!p.hidden || p.name === initial))
  const [picked, setPicked] = useState(initial ?? '')
  const [agentPicked, setAgent] = useState<Agent>(loadAgent)
  // 没指定项目就用上次的，再不行用第一个
  const project = picked || [loadProject(), usable[0]?.name].find((p) => p && usable.some((u) => u.name === p)) || ''
  const path = usable.find((p) => p.name === project)?.path
  // 记住的 CLI 可能在这台 VPS 上没装
  const agent = agents.includes(agentPicked) ? agentPicked : 'claude'

  function pickAgent(a: Agent) {
    setAgent(a)
    saveAgent(a)
  }

  function startTerminal() {
    if (!project || !path) return
    saveProject(project)
    if (agent === 'codex') {
      navigate(href.term(`${termName(path, undefined, agent)}-${randHex(8)}`, { project, mode: agent }))
      return
    }
    const id = uuid4()
    navigate(href.term(termName(path, id, agent), { project, mode: agent, new: id }))
  }

  return (
    <>
      <PageHeader title="新对话" subtitle={path} />
      <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-4 overflow-y-auto p-6 text-center">
        <p className="text-lg font-medium">在哪个项目里干活？</p>
        <Select value={project} onValueChange={setPicked}>
          <SelectTrigger className="w-72 max-w-full">
            <FolderIcon className="size-4 text-muted-foreground" />
            <SelectValue placeholder="选择项目" />
          </SelectTrigger>
          <SelectContent position="popper">
            {usable.map((p) => (
              <SelectItem key={p.name} value={p.name}>
                {p.name}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        {agents.length > 1 && (
          <div className="inline-flex gap-0.5 rounded-lg border bg-card p-0.5" role="radiogroup" aria-label="用哪个 CLI">
            {agents.map((a) => (
              <button
                key={a}
                type="button"
                role="radio"
                aria-checked={agent === a}
                onClick={() => pickAgent(a)}
                className={cn('rounded-md px-3 py-1 text-sm text-muted-foreground', agent === a && 'bg-muted font-medium text-foreground')}
              >
                {agentLabel[a]}
              </button>
            ))}
          </div>
        )}
        {agent === 'claude' ? (
          <p className="max-w-sm text-sm text-balance text-muted-foreground">
            发出第一条消息就在 VPS 上新开一个 tmux 会话跑 Claude。页面关了、rcweb 重启了它都照跑，右上角随时能切到同一个 TUI 的终端。
          </p>
        ) : (
          <>
            <Button disabled={!path} onClick={startTerminal}>
              <PlayIcon /> 开始
            </Button>
            <p className="max-w-sm text-sm text-balance text-muted-foreground">
              {agentLabel[agent]} 没有网页对话，在 VPS 上新开一个 tmux 会话、直接进终端。会话暂时没有状态和通知。
            </p>
          </>
        )}
      </div>
      {agent === 'claude' && <StartComposer key={project} project={project || undefined} />}
    </>
  )
}
