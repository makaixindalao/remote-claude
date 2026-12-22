import { Fragment, lazy, Suspense, useEffect, useState, type ReactNode } from 'react'
import { ThemeProvider } from 'next-themes'
import { toast } from 'sonner'
import { SidebarInset } from '@/components/ui/sidebar'
import { Toaster } from '@/components/ui/sonner'
import { TooltipProvider } from '@/components/ui/tooltip'
import { AppSidebar } from '@/components/app-sidebar'
import { ConfirmHost } from '@/components/confirm'
import { Login } from '@/components/login'
import { OfflineView } from '@/components/machines'
import { Panes } from '@/components/panes'
import { ResizableSidebarProvider } from '@/components/sidebar-resizer'
import { StatusBar } from '@/components/status-bar'
import { DataProvider, useData } from '@/hooks/use-data'
import { BUILD_TOAST } from '@/lib/build'
import { clearCache } from '@/lib/cache'
import { forgetChats } from '@/lib/chat-cache'
import { stopPrefetch } from '@/lib/chat-prefetch'
import { type Machine } from '@/lib/api'
import { DEFAULT_HOST, enterHost, HOST, HUB_ONLY, lastHost, legacyLink, onHostChange, setHub, useHostScope } from '@/lib/host'
import { parseHash } from '@/lib/route'
import { clearTranslateCache } from '@/lib/translate'
import { ChatView } from '@/views/chat'
import { HomeView } from '@/views/home'
import { NewChatView } from '@/views/new-chat'
import { ProjectView } from '@/views/project'
import { SessionView } from '@/views/session'
import { SettingsView } from '@/views/settings'
import { FirstMachine } from '@/views/settings-machines'
import { WorkflowView } from '@/views/workflow'

// xterm 占了前端包的一大半，只在打开终端时才下载
const TermView = lazy(() => import('@/views/terminal').then((m) => ({ default: m.TermView })))
// 演示页只在打开 #/demo 时下载
const DemoView = lazy(() => import('@/views/demo').then((m) => ({ default: m.DemoView })))

// 只当网页主机（lib/host.ts 的 HUB_ONLY）：主机不算一台机器，地址里没写是哪台的话先定一台 ——
// 上次看的那台还在就是它，不然第一台在线的，都不在线就第一台（页面上说它没连上）。一台都没有：false
async function pickHost(): Promise<boolean> {
  if (!HUB_ONLY || HOST) return true
  const list = await fetch('/api/machines?at=')
    .then((r) => (r.ok ? (r.json() as Promise<Machine[]>) : []))
    .catch(() => [] as Machine[])
  // 旧链接（以前主机自己跑对话时的 #/c/… 这些）落到主机指定的那台，只开首页的回到上次那台
  const last = legacyLink(location.hash) && list.some((m) => m.host === DEFAULT_HOST) ? DEFAULT_HOST : lastHost()
  const pick = list.find((m) => m.host === last && m.online) ?? list.find((m) => m.online) ?? list.find((m) => m.host === last) ?? list[0]
  if (!pick) return false
  enterHost(pick.host)
  return true
}

// 登录过了：问一下主机是哪种（/api/me），再定看哪台
async function boot(): Promise<'in' | 'out' | 'empty'> {
  const r = await fetch('/api/me').catch(() => null)
  if (!r?.ok) return 'out'
  setHub(await r.json().catch(() => ({})))
  return (await pickHost()) ? 'in' : 'empty'
}

export default function App() {
  // empty：只当网页主机、一台机器都还没接进来，先领着接第一台
  const [auth, setAuth] = useState<'checking' | 'in' | 'out' | 'empty'>('checking')

  useEffect(() => {
    boot().then(setAuth)
    const onUnauthorized = () => setAuth('out')
    window.addEventListener('rcweb:unauthorized', onUnauthorized)
    return () => window.removeEventListener('rcweb:unauthorized', onUnauthorized)
  }, [])

  async function logout() {
    await fetch('/api/logout', { method: 'POST' }).catch(() => {})
    stopPrefetch()
    forgetChats()
    clearTranslateCache()
    await clearCache() // 同一台电脑换人用，别留着上一个人的对话
    setAuth('out')
  }

  return (
    <ThemeProvider attribute="class" defaultTheme="system" enableSystem disableTransitionOnChange>
      <TooltipProvider>
        {auth === 'out' && <Login onDone={() => void boot().then(setAuth)} />}
        {auth === 'empty' && (
          <FirstMachine
            onReady={(host) => {
              enterHost(host)
              setAuth('in')
            }}
          />
        )}
        {auth === 'in' && (
          <ResizableSidebarProvider className="h-dvh min-h-0">
            <HostScope>
              <DataProvider>
                <AppSidebar onLogout={logout} />
                <SidebarInset className="min-h-0 min-w-0 overflow-hidden">
                  <Panes render={renderRoute} />
                  <StatusBar />
                </SidebarInset>
              </DataProvider>
            </HostScope>
          </ResizableSidebarProvider>
        )}
        <Toaster position="top-center" />
        <ConfirmHost />
      </TooltipProvider>
    </ThemeProvider>
  )
}

// 提示条不在 HostScope 里，换机器时还挂着：上一台留下的「撤销」到了这一台再点，撤的就是这一台上同名的东西了，收掉
onHostChange(() => toast.getToasts().forEach((t) => t.id !== BUILD_TOAST && toast.dismiss(t.id)))

// 和机器有关的页面都在这里面：换一台（lib/host.ts）就整个拆掉、按新的一台重建，里面记着的东西串不到另一台上去。
// 留在外面的（登录、主题、侧栏开合和宽度）和看哪台无关，换的时候不动 —— 所以不用重新载入，页面不会白一下
function HostScope({ children }: { children: ReactNode }) {
  const host = useHostScope()
  if (host === null) return null
  return <Fragment key={host}>{children}</Fragment>
}

// 页面能分栏（components/panes.tsx）：每一栏各开各的地址，地址栏里写的是当前那一栏的。只有一栏时和不分栏一样
const renderRoute = (hash: string) => <Routes hash={hash} />

function Routes({ hash }: { hash: string }) {
  const route = parseHash(hash)
  const { offline } = useData()
  // 看的是节点而它没连着；外观之类的设置不靠它，照常打开
  if (offline && route.name !== 'settings') return <OfflineView />
  // key 保证换一个会话 / 对话 / 终端时整个视图重建，不串状态
  switch (route.name) {
    case 'new':
      return <NewChatView key={route.project ?? ''} project={route.project} />
    case 'project':
      return <ProjectView key={route.project} project={route.project} />
    case 'workflow':
      return <WorkflowView key={route.id} id={route.id} initialUnit={route.unit} />
    case 'session':
      return <SessionView key={route.id} project={route.project} id={route.id} agent={route.agent} />
    case 'chat':
      return <ChatView key={route.id} id={route.id} />
    case 'term':
      return (
        <Suspense fallback={null}>
          <TermView key={route.session} {...route} />
        </Suspense>
      )
    case 'settings':
      return <SettingsView tab={route.tab ?? 'appearance'} />
    case 'demo':
      return (
        <Suspense fallback={null}>
          <DemoView />
        </Suspense>
      )
  }
  return <HomeView />
}
