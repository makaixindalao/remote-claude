import { memo, useState } from 'react'
import { BrainIcon, ChevronRightIcon, LanguagesIcon, Loader2Icon, RotateCwIcon } from 'lucide-react'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible'
import { CopyButton } from '@/components/copy-button'
import { Markdown } from '@/components/markdown'
import { href } from '@/lib/route'
import { useNearViewport, useTranslateConfig, useTranslation } from '@/lib/translate'
import { cn } from '@/lib/utils'

// 模型回复正文：开启自动翻译且识别为英文时译为中文；
// replace 模式默认展示中文译文、一键切回原文，bilingual 模式在原文下方附带译文。
export const AssistantReply = memo(function AssistantReply({ text, copy }: { text: string; copy?: boolean }) {
  const cfg = useTranslateConfig()
  const { ref, seen } = useNearViewport(cfg.enabled && cfg.reply)
  const tr = useTranslation(text, 'reply', seen)
  const [showOriginal, setShowOriginal] = useState(false)

  if (!tr.shouldTranslate) {
    if (!copy) return <Markdown text={text} className="text-sm leading-relaxed" />
    return (
      <>
        <Markdown text={text} className="text-sm leading-relaxed" />
        <div className="mt-1.5 -ml-2 flex">
          <CopyButton text={text} pinned />
        </div>
      </>
    )
  }

  const bilingual = cfg.display === 'bilingual'
  const ready = tr.status === 'done' && !!tr.translated
  const showingTranslated = !bilingual && ready && !showOriginal
  const copyValue = showingTranslated ? tr.translated! : text

  return (
    <div ref={ref}>
      <Markdown text={showingTranslated ? tr.translated! : text} className="text-sm leading-relaxed" />

      {bilingual && ready && (
        <div className="mt-2.5 border-t border-dashed border-border pt-2.5">
          <div className="mb-1 flex items-center gap-1.5 text-[11px] text-muted-foreground">
            <LanguagesIcon className="size-3" />
            <span>中文译文</span>
          </div>
          <Markdown text={tr.translated!} className="text-sm leading-relaxed" />
        </div>
      )}

      <div className="mt-1.5 -ml-2 flex flex-wrap items-center gap-1 empty:hidden">
        {tr.status === 'loading' && (
          <span className="inline-flex h-7 items-center gap-1.5 px-2 text-xs text-muted-foreground">
            <Loader2Icon className="size-3 animate-spin" />
            正在翻译…
          </span>
        )}

        {!bilingual && ready && (
          <button
            type="button"
            onClick={() => setShowOriginal((v) => !v)}
            title={showOriginal ? '切换为中文译文' : '切换为英文原文'}
            className={cn(
              'inline-flex h-7 items-center gap-1.5 rounded-md px-2 text-xs text-muted-foreground transition-colors outline-none',
              'hover:bg-muted hover:text-foreground focus-visible:text-foreground focus-visible:ring-2 focus-visible:ring-ring/50',
            )}
          >
            <LanguagesIcon className="size-3.5" />
            {showOriginal ? '查看译文' : '已译 · 查看原文'}
          </button>
        )}

        {tr.status === 'error' && (
          <span className="inline-flex flex-wrap items-center gap-1.5 px-2 text-xs text-muted-foreground">
            <span className="text-destructive">翻译失败：{tr.error}</span>
            <button
              type="button"
              onClick={tr.retry}
              className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-foreground transition-colors hover:bg-muted focus-visible:ring-2 focus-visible:ring-ring/50 focus-visible:outline-none"
            >
              <RotateCwIcon className="size-3" /> 重试
            </button>
            <a href={href.settings('translate')} className="underline underline-offset-2 hover:text-foreground">
              设置
            </a>
          </span>
        )}

        {copy && <CopyButton text={copyValue} pinned />}
      </div>
    </div>
  )
})

// 思考过程：折叠状态下不发起翻译，展开且进入视口后才自动翻译英文思考内容。
export function ThinkingBlock({ text, open }: { text: string; open: boolean }) {
  const [isOpen, setIsOpen] = useState(open)
  const [showOriginal, setShowOriginal] = useState(false)
  const cfg = useTranslateConfig()
  const { ref, seen } = useNearViewport(isOpen && cfg.enabled && cfg.thinking)
  const tr = useTranslation(text, 'thinking', isOpen && seen)

  const bilingual = cfg.display === 'bilingual'
  const ready = tr.shouldTranslate && tr.status === 'done' && !!tr.translated

  return (
    <Collapsible open={isOpen} onOpenChange={setIsOpen}>
      <div ref={ref} className="flex flex-wrap items-center gap-2">
        <CollapsibleTrigger className="group flex items-center gap-2 py-1 text-xs text-muted-foreground hover:text-foreground">
          <BrainIcon className="size-3.5" />
          思考过程
          <ChevronRightIcon className="size-3.5 transition-transform group-data-[state=open]:rotate-90" />
        </CollapsibleTrigger>

        {isOpen && tr.shouldTranslate && tr.status === 'loading' && (
          <span className="inline-flex items-center gap-1 text-[11px] text-muted-foreground">
            <Loader2Icon className="size-3 animate-spin" />
            正在翻译…
          </span>
        )}

        {isOpen && ready && !bilingual && (
          <button
            type="button"
            onClick={() => setShowOriginal((v) => !v)}
            title={showOriginal ? '切换为中文译文' : '切换为英文原文'}
            className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[11px] text-muted-foreground transition-colors hover:bg-muted hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring/50 focus-visible:outline-none"
          >
            <LanguagesIcon className="size-3" />
            {showOriginal ? '查看译文' : '查看原文'}
          </button>
        )}

        {isOpen && ready && bilingual && (
          <span className="inline-flex items-center gap-1 text-[11px] text-muted-foreground">
            <LanguagesIcon className="size-3" />
            双语
          </span>
        )}

        {isOpen && tr.shouldTranslate && tr.status === 'error' && (
          <span className="inline-flex items-center gap-1.5 text-[11px] text-muted-foreground">
            <span className="text-destructive" title={tr.error}>
              翻译失败
            </span>
            <button
              type="button"
              onClick={tr.retry}
              className="inline-flex items-center gap-0.5 rounded px-1 py-0.5 text-foreground transition-colors hover:bg-muted focus-visible:ring-2 focus-visible:ring-ring/50 focus-visible:outline-none"
            >
              <RotateCwIcon className="size-2.5" />
              重试
            </button>
            <a href={href.settings('translate')} className="underline underline-offset-2 hover:text-foreground">
              设置
            </a>
          </span>
        )}
      </div>

      <CollapsibleContent>
        {ready && bilingual ? (
          <div className="mt-2 space-y-2.5 border-l-2 pl-3.5 text-xs text-muted-foreground">
            <Markdown text={text} />
            <div className="border-t border-dashed border-border pt-2">
              <Markdown text={tr.translated!} className="text-foreground/85" />
            </div>
          </div>
        ) : (
          <Markdown text={ready && !showOriginal ? tr.translated! : text} className="mt-2 border-l-2 pl-3.5 text-xs text-muted-foreground" />
        )}
      </CollapsibleContent>
    </Collapsible>
  )
}
