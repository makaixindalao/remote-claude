import { useEffect, useState } from 'react'
import { ChevronDownIcon, EllipsisIcon, EyeIcon, EyeOffIcon, FolderIcon, MessageSquarePlusIcon, Trash2Icon, XIcon } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardAction, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { useSidebar } from '@/components/ui/sidebar'
import { Skeleton } from '@/components/ui/skeleton'
import { AgentBadge } from '@/components/agent-badge'
import { HealthMark, healthSummary } from '@/components/agent-health'
import { PageHeader } from '@/components/page-header'
import { ActivityDot, StatusDot, statusLabel } from '@/components/state-dot'
import { useData } from '@/hooks/use-data'
import { agentLabel, agentOf } from '@/lib/agents'
import { api, isAgent, type Project, type SessionInfo, type TmuxSession } from '@/lib/api'
import { quietFor, timeAgo, timeUntil } from '@/lib/format'
import { statusText } from '@/lib/palette'
import { cn } from '@/lib/utils'
import { href, termName } from '@/lib/route'

// 首页：手机上侧栏收着，所以把侧栏里的列表在这里再摆一遍；另外把各项目最近的会话合成一张表放前面，
// 打开页面最常做的就是接着刚才那个会话

export function HomeView() {
  const { projects, tmux, loaded, agents, showHidden, setShowHidden } = useData()
  const { isMobile, state } = useSidebar()
  const sidebarShown = !isMobile && state === 'expanded'
  // 隐藏了的项目不出现在「最近会话」里，项目卡片收在最后、点开才摆出来
  const shown = projects.filter((p) => !p.hidden)
  const hidden = projects.filter((p) => p.hidden)
  const recent = useRecentSessions(shown, loaded)
  const chats = tmux.filter(isAgent)
  const terms = tmux.filter((t) => !isAgent(t))

  return (
    <>
      <PageHeader title="remote-claude" subtitle={`VPS 上的 ${agents.map((a) => (a === 'claude' ? 'Claude Code' : agentLabel[a])).join(' / ')}`}>
        {/* 侧栏开着时顶上已经有「新对话」了，这里只在侧栏收起（手机、桌面折叠）时补一个 */}
        {!sidebarShown && (
          <Button size="sm" asChild>
            <a href={href.newSession()}>
              <MessageSquarePlusIcon /> 新对话
            </a>
          </Button>
        )}
      </PageHeader>
      <div className="min-h-0 flex-1 overflow-y-auto">
        <div className="mx-auto max-w-5xl space-y-8 p-4 md:p-6">
          {chats.length > 0 && (
            <Section title="对话">
              {chats.map((t) => (
                <TmuxCard key={t.name} t={t} />
              ))}
            </Section>
          )}

          {recent === undefined && (
            <Section title="最近会话" list>
              {[0, 1, 2].map((i) => (
                <Skeleton key={i} className="h-15 rounded-none" />
              ))}
            </Section>
          )}
          {!!recent?.length && (
            <Section title="最近会话" list>
              {recent.map((s) => {
                return (
                  <a
                    key={`${s.project}/${s.id}`}
                    href={s.tmux && s.status ? href.running(s.tmux, s.agent) : href.session(s.project, s.id, agentOf(s.agent))}
                    className="flex items-center gap-3 px-4 py-3 transition-colors hover:bg-muted/50"
                  >
                    {s.status && <StatusDot status={s.status} agent={agentOf(s.agent)} />}
                    <div className="min-w-0 flex-1">
                      <div className="flex items-center gap-1.5 text-sm">
                        <AgentBadge agent={s.agent} />
                        <span className="truncate">{s.title || <span className="text-muted-foreground">（无标题）</span>}</span>
                      </div>
                      <div className="mt-0.5 flex items-center gap-2 text-xs text-muted-foreground">
                        <span className="truncate">{s.project}</span>
                        <span className="shrink-0">{timeAgo(s.mtime)}</span>
                        {s.status && <span className={cn('shrink-0 font-medium text-foreground', statusText[s.status])}>{statusLabel[s.status]}</span>}
                      </div>
                    </div>
                  </a>
                )
              })}
            </Section>
          )}

          {terms.length > 0 && (
            <Section title="终端 · tmux">
              {terms.map((t) => (
                <TmuxCard key={t.name} t={t} />
              ))}
            </Section>
          )}

          <Section title="项目">
            {!loaded && [0, 1, 2].map((i) => <Skeleton key={i} className="h-28 rounded-xl" />)}
            {loaded && projects.length === 0 && <p className="text-sm text-muted-foreground">没有找到项目。检查 RCWEB_ROOT / RCWEB_PROJECTS。</p>}
            {loaded && projects.length > 0 && shown.length === 0 && !showHidden && (
              <p className="text-sm text-muted-foreground">项目都隐藏了。</p>
            )}
            {shown.map((p) => (
              <ProjectCard key={p.name} p={p} />
            ))}
            {hidden.length > 0 && (
              <button
                type="button"
                aria-expanded={showHidden}
                onClick={() => setShowHidden(!showHidden)}
                className="col-span-full flex items-center gap-1.5 justify-self-start rounded-md py-1 text-sm text-muted-foreground transition-colors hover:text-foreground"
              >
                <EyeOffIcon className="size-4" />
                已隐藏 {hidden.length} 个项目
                <ChevronDownIcon className={cn('size-4 transition-transform', showHidden && 'rotate-180')} />
              </button>
            )}
            {showHidden && hidden.map((p) => <ProjectCard key={p.name} p={p} />)}
          </Section>
        </div>
      </div>
    </>
  )
}

// 一个 tmux 会话的卡片（和侧栏里的那一行是同一套信息）：整张卡片点进去，右上角的 … 里结束 / 删除 / 关闭
function TmuxCard({ t }: { t: TmuxSession }) {
  const { closeChat, closeTerminal } = useData()
  const agent = isAgent(t)
  const quiet = t.status !== 'running' && quietFor(t.lastActive)
  const line = agent
    ? [t.doing, t.path.split('/').filter(Boolean).pop(), quiet]
    : [t.command, timeAgo(t.lastActive ?? 0), t.expiresAt && `${timeUntil(t.expiresAt)}自动关闭`, t.path]
  const health = healthSummary(t.health)
  return (
    <Card size="sm" className="relative transition-colors hover:bg-muted/50">
      <CardHeader>
        {/* min-w-0：标题长了自己截断，别把右上角的菜单挤出卡片 */}
        <CardTitle className="flex min-w-0 items-center gap-2">
          {t.status ? <StatusDot status={t.status} agent={agentOf(t.agent)} /> : <ActivityDot at={t.lastActive} />}
          {/* 链接撑满整张卡片；右上角的菜单叠在它上面 */}
          <a href={t.chat ? href.chat(t.name) : href.term(t.name, { mode: 'attach' })} className="truncate after:absolute after:inset-0">
            {agent ? t.title || (t.chat ? '新对话' : t.name) : t.name}
          </a>
          <AgentBadge agent={t.agent} />
          <HealthMark health={t.health} className="relative z-10" />
        </CardTitle>
        <CardDescription className="min-w-0 truncate">
          {t.status && (
            <>
              <span className={cn(statusText[t.status] && 'font-medium', statusText[t.status])}>{statusLabel[t.status]}</span> ·{' '}
            </>
          )}
          {line.filter(Boolean).join(' · ')}
          {/* codex / grok：模型、上下文和限额用了多少；出了问题把原因写出来 */}
          {(health || t.health?.notes?.length) && (
            <span className="mt-0.5 block truncate text-xs">
              {health}
              {t.health?.notes?.[0] && <span className={t.health.level === 'error' ? 'text-(--rc-error)' : 'text-(--rc-waiting)'}> · {t.health.notes[0]}</span>}
            </span>
          )}
        </CardDescription>
        <CardAction className="relative z-10 flex items-center gap-1">
          {t.attached > 0 && <Badge variant="secondary">{t.attached} 处连着</Badge>}
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button variant="ghost" size="icon-sm" aria-label={agent ? '对话操作' : '终端操作'} className="text-muted-foreground">
                <EllipsisIcon />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end">
              {t.chat ? (
                <>
                  <DropdownMenuItem onClick={() => closeChat(t)}>
                    <XIcon /> 结束对话
                  </DropdownMenuItem>
                  <DropdownMenuItem variant="destructive" onClick={() => closeChat(t, true)}>
                    <Trash2Icon /> 删除对话
                  </DropdownMenuItem>
                </>
              ) : (
                <DropdownMenuItem variant="destructive" onClick={() => closeTerminal(t)}>
                  <XIcon /> 关闭终端
                </DropdownMenuItem>
              )}
            </DropdownMenuContent>
          </DropdownMenu>
        </CardAction>
      </CardHeader>
    </Card>
  )
}

function ProjectCard({ p }: { p: Project }) {
  const { hideProject } = useData()
  return (
    <Card size="sm" className={cn(p.hidden && 'bg-card/50')}>
      <CardHeader>
        <CardTitle className={cn('flex items-center gap-2', p.hidden && 'text-muted-foreground')}>
          <FolderIcon className="size-4 shrink-0 text-muted-foreground" />
          <a href={href.project(p.name)} className="truncate hover:underline">
            {p.name}
          </a>
        </CardTitle>
        <CardDescription>{p.exists ? `${p.sessions} 个会话${p.lastActive ? ` · ${timeAgo(p.lastActive)}` : ''}` : '目录不存在'}</CardDescription>
        <CardAction>
          {p.hidden ? (
            <Button variant="ghost" size="sm" onClick={() => hideProject(p.name, false)}>
              <EyeIcon /> 取消隐藏
            </Button>
          ) : (
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button variant="ghost" size="icon-sm" aria-label="项目操作" className="text-muted-foreground">
                  <EllipsisIcon />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end">
                <DropdownMenuItem onClick={() => hideProject(p.name, true)}>
                  <EyeOffIcon /> 隐藏项目
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          )}
        </CardAction>
      </CardHeader>
      <div className="flex gap-2 px-3">
        <Button variant="outline" size="sm" asChild>
          <a href={href.project(p.name)}>会话记录</a>
        </Button>
        <Button variant="outline" size="sm" disabled={!p.exists} asChild={p.exists}>
          {p.exists ? <a href={href.newSession(p.name)}>新对话</a> : <span>新对话</span>}
        </Button>
        <Button variant="outline" size="sm" disabled={!p.exists} asChild={p.exists}>
          {p.exists ? <a href={href.term(termName(p.path), { project: p.name, mode: 'claude' })}>终端</a> : <span>终端</span>}
        </Button>
      </div>
    </Card>
  )
}

function Section({ title, list, children }: { title: string; list?: boolean; children: React.ReactNode }) {
  return (
    <section className="space-y-3">
      <h2 className="text-sm font-medium text-muted-foreground">{title}</h2>
      <div className={list ? 'divide-y overflow-hidden rounded-xl border bg-card' : 'grid gap-3 sm:grid-cols-2 lg:grid-cols-3'}>{children}</div>
    </section>
  )
}

const RECENT = 8

// 每个项目各取最近 8 个再合起来排。只在某个项目的 lastActive 变了时重拉，不跟着每 10 秒的刷新一起打一遍
function useRecentSessions(projects: Project[], loaded: boolean) {
  const [recent, setRecent] = useState<(SessionInfo & { project: string })[]>()
  const key = projects
    .filter((p) => p.exists && p.sessions > 0)
    .map((p) => `${p.name}\n${p.lastActive}`)
    .join('\n\n')

  useEffect(() => {
    if (!loaded) return
    const names = key ? key.split('\n\n').map((k) => k.split('\n')[0]) : []
    let stale = false
    Promise.allSettled(
      names.map((p) =>
        api<SessionInfo[]>(`/api/sessions?project=${encodeURIComponent(p)}&limit=${RECENT}&filter=active`).then((l) => l.map((s) => ({ ...s, project: p }))),
      ),
    ).then((got) => {
      if (stale) return
      const all = got.flatMap((r) => (r.status === 'fulfilled' ? r.value : []))
      setRecent(all.sort((a, b) => b.mtime - a.mtime).slice(0, RECENT))
    })
    return () => {
      stale = true
    }
  }, [key, loaded])

  return recent
}
