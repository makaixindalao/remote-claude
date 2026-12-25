import { useId, useState } from 'react'
import { SquareTerminalIcon } from 'lucide-react'
import { AgentSwitch } from '@/components/agent-switch'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { PageHeader } from '@/components/page-header'
import { liveByProject, ProjectPicker, ProjectStats, useRecencyOrder } from '@/components/project-picker'
import { StartComposer } from '@/components/start-composer'
import { useData } from '@/hooks/use-data'
import { agentLabel, hasChat, type Agent } from '@/lib/agents'
import { usePaneProject } from '@/lib/panes'
import { loadProject, saveProject } from '@/lib/prefs'
import { href, navigate, termName, uuid4 } from '@/lib/route'
import { cn } from '@/lib/utils'

// 新对话：选项目、选用哪个 CLI（默认 claude，每次进来都从它开始）。项目直接铺开，最近有动静的排前面，
// 顶上一行统计（components/project-picker.tsx）。claude、codex、agy（Antigravity）、omp、opencode 都是网页对话 ——
// 发出第一条消息就在 VPS 上新开一个 tmux 会话跑它，界面是对话，随时能切到同一个 TUI 的终端。
// grok 没有网页对话，点「进终端」直接开：预先定好会话 ID（--session-id），
// tmux 名和「终端里继续」拼的一样（gk-<目录名>-<ID 前 8 位>）

export function NewChatView({ project: initial }: { project?: string }) {
  const { projects, tmux, agents, name, loaded, fresh } = useData()
  const where = name || 'VPS' // 在哪台机器上开（lib/host.ts）
  // 隐藏了的项目不列，除非是点它的「新对话」进来的
  const usable = useRecencyOrder(
    projects.filter((p) => p.exists && (!p.hidden || p.name === initial)),
    fresh,
  )
  const hidden = projects.filter((p) => p.exists && p.hidden && p.name !== initial).length
  const [picked, setPicked] = useState(initial ?? '')
  const [agentPicked, setAgent] = useState<Agent>('claude')
  // 没指定项目就用上次的，再不行用最近有动静的那个
  const project = picked || [loadProject(), usable[0]?.name].find((p) => p && usable.some((u) => u.name === p)) || ''
  const path = usable.find((p) => p.name === project)?.path
  usePaneProject(project || undefined) // 往旁边拆新的一栏（lib/panes.ts）时沿用这里选着的项目
  // 换了机器，选着的那个 CLI 那台上可能没装
  const agent = agents.includes(agentPicked) ? agentPicked : 'claude'
  const who = agentLabel[agent]
  const heading = useId()

  function startTerminal() {
    if (!project || !path) return
    saveProject(project)
    const id = uuid4()
    navigate(href.term(termName(path, id, agent), { project, mode: agent, new: id }))
  }

  return (
    <>
      <PageHeader title="新对话" subtitle={path} />
      <div className="min-h-0 flex-1 overflow-y-auto">
        <div className="@container mx-auto max-w-5xl space-y-8 p-4 md:p-8">
          {!loaded && (
            <>
              <Skeleton className="h-27 rounded-xl" />
              <div className="grid gap-3 @xl:grid-cols-2 @4xl:grid-cols-3">
                {[0, 1, 2].map((i) => (
                  <Skeleton key={i} className="h-19 rounded-xl" />
                ))}
              </div>
            </>
          )}
          {loaded && usable.length === 0 && (
            <p className="text-sm text-muted-foreground">
              {hidden > 0 ? '项目都隐藏了，到首页最下面把要用的取消隐藏。' : '没有找到项目。检查 RCWEB_ROOT / RCWEB_PROJECTS。'}
            </p>
          )}
          {loaded && usable.length > 0 && (
            <>
              <ProjectStats projects={usable} tmux={tmux} hidden={hidden} where={where} />

              <section className="space-y-3.5">
                <div className="flex items-baseline justify-between gap-3">
                  <h2 id={heading} className="text-base font-medium">
                    在哪个项目里干活？
                  </h2>
                  <span className="shrink-0 text-xs text-muted-foreground">最近有动静的在前</span>
                </div>
                <ProjectPicker projects={usable} value={project} onChange={setPicked} live={liveByProject(projects, tmux)} labelledBy={heading} />
              </section>

              <section className="space-y-3.5">
                {agents.length > 1 && <h2 className="text-base font-medium">用哪个 CLI？</h2>}
                {/* 5–6 个 CLI 在宽处拉通单排展示、说明落到下方，不把单选条挤成缺一格的两行；4 个以内照旧在宽处并排 */}
                <div
                  className={cn(
                    'flex flex-col gap-3',
                    agents.length === 4 ? '@4xl:flex-row @4xl:items-center @4xl:gap-6' : agents.length <= 3 ? '@2xl:flex-row @2xl:items-center @2xl:gap-6' : '',
                  )}
                >
                  {agents.length > 1 && (
                    <AgentSwitch
                      agents={agents}
                      value={agent}
                      onChange={setAgent}
                      className={cn(
                        'w-full shrink-0',
                        agents.length >= 7
                          ? '@4xl:max-w-5xl'
                          : agents.length === 6
                            ? '@3xl:max-w-4xl'
                            : agents.length === 5
                              ? '@2xl:max-w-3xl'
                              : agents.length === 4
                                ? '@lg:max-w-xl @4xl:w-[34rem]'
                                : '@2xl:w-80',
                      )}
                    />
                  )}
                  {hasChat(agent) ? (
                    <p className={cn('text-sm text-pretty text-muted-foreground', agents.length > 4 ? 'max-w-[65ch]' : 'max-w-[34rem]')}>
                      {agent === 'dsh' || agent === 'agy' || agent === 'opencode' ? (
                        <>
                          发出第一条消息就通过原生 ACP 在 {where} 上直接运行 {who}（无需 tmux，与原生终端共用会话记录）。需要审批的操作会变成卡片，在网页里点就行；也可以随时在会话记录页点「终端里继续」打开原生 TUI。
                        </>
                      ) : (
                        <>
                          发出第一条消息就在 {where} 上新开一个终端跑 {who}（那台开着 Orca 就开在 Orca 里，不然开在 tmux 里）。页面关了、rcweb 重启了它都照跑，右上角随时能切到同一个 TUI 的终端。
                          {agent !== 'claude' && '它要你批准的命令会变成卡片，在这里点就行。'}
                        </>
                      )}
                    </p>
                  ) : (
                    <div className="flex flex-wrap items-center gap-x-4 gap-y-3">
                      <p className="max-w-[26rem] text-sm text-pretty text-muted-foreground">
                        {who} 没有网页对话。在 {where} 上新开一个终端跑它（开着 Orca 就开在 Orca 里），直接进终端用。
                      </p>
                      <Button disabled={!path} onClick={startTerminal}>
                        <SquareTerminalIcon /> 进终端跑 {who}
                      </Button>
                    </div>
                  )}
                </div>
              </section>
            </>
          )}
        </div>
      </div>
      {/* 换 CLI 不重建输入框：打了一半的字、加好的附件都留着 */}
      {hasChat(agent) && <StartComposer key={project} project={project || undefined} agent={agent} />}
    </>
  )
}
