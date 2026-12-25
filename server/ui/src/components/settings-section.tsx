import type { ReactNode } from 'react'

// 设置页的一块：小标题 + 一句说明，标题右边可以放按钮。挂上去时淡入、往上落一点（换一页就是新的一页落下来）
export function SettingsSection({ title, desc, action, children }: { title: ReactNode; desc?: ReactNode; action?: ReactNode; children: ReactNode }) {
  return (
    <section className="animate-in space-y-3.5 duration-300 ease-out-expo fade-in-0 slide-in-from-bottom-1">
      <div className="flex flex-wrap items-end justify-between gap-x-4 gap-y-2">
        <div className="min-w-[min(100%,16rem)] flex-1">
          <h2 className="text-sm font-medium">{title}</h2>
          {desc && <p className="mt-0.5 text-xs text-muted-foreground">{desc}</p>}
        </div>
        {action && <div className="flex shrink-0 items-center gap-2">{action}</div>}
      </div>
      {children}
    </section>
  )
}
