import agy from '@/assets/agents/agy.svg?inline'
import codex from '@/assets/agents/codex.svg?inline'
import dsh from '@/assets/agents/dsh.svg?inline'
import grokDark from '@/assets/agents/grok-dark.svg?inline'
import grokLight from '@/assets/agents/grok-light.svg?inline'
import omp from '@/assets/agents/omp.svg?inline'
import opencodeDark from '@/assets/agents/opencode-dark.svg?inline'
import opencodeLight from '@/assets/agents/opencode-light.svg?inline'
import { Logo } from '@/components/logo'
import type { Agent } from '@/lib/agents'
import { cn } from '@/lib/utils'

// 各 CLI 的标志，都是它们自己的图形和颜色，透明底。文件在 assets/agents/，只去掉了底色、裁了留白，形状没动。出处：
//   codex     @lobehub/icons-static-svg 的 codex.svg 和它登记的渐变色（没找到 OpenAI 自己放出的矢量文件，形状和 ChatGPT.app 里的 Codex 图标对过）
//   grok      grok.com/images/favicon.svg
//   agy       antigravity.google/favicon.svg
//   omp       github.com/can1357/oh-my-pi 的 site/public/favicon.svg
//   opencode  github.com/sst/opencode 的 opencode-logo-transparent-{light,dark}.svg
//   dsh       DSH 网页端自带的 favicon.svg（DeepSeek 的鲸鱼），它是纯黑 / 纯白的，这里上 DeepSeek 的品牌蓝
// claude 用产品标志那一个（components/logo.tsx）。
// 用 <img> 而不是内联 <svg>：里面的渐变、滤镜靠 id 引用，同一页放好几个会互相串；agy 有十层模糊，当图片只算一次。
// 单色的（grok、opencode）深浅色主题各一张
const MARKS: Record<Exclude<Agent, 'claude'>, { light: string; dark?: string }> = {
  codex: { light: codex },
  grok: { light: grokLight, dark: grokDark },
  agy: { light: agy },
  omp: { light: omp },
  opencode: { light: opencodeLight, dark: opencodeDark },
  dsh: { light: dsh },
}

export function AgentMark({ agent, className }: { agent: Agent; className?: string }) {
  const cls = cn('size-5 shrink-0', className)
  if (agent === 'claude') return <Logo className={cls} />
  const { light, dark } = MARKS[agent]
  return (
    <>
      <img src={light} alt="" aria-hidden draggable={false} className={cn(cls, dark && 'dark:hidden')} />
      {dark && <img src={dark} alt="" aria-hidden draggable={false} className={cn(cls, 'hidden dark:block')} />}
    </>
  )
}
