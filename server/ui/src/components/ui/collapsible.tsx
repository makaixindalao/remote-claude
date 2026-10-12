import { cn } from "cn"
import { Collapsible as CollapsiblePrimitive } from "radix-ui"

function Collapsible({
  ...props
}: React.ComponentProps<typeof CollapsiblePrimitive.Root>) {
  return <CollapsiblePrimitive.Root data-slot="collapsible" {...props} />
}

function CollapsibleTrigger({
  ...props
}: React.ComponentProps<typeof CollapsiblePrimitive.CollapsibleTrigger>) {
  return (
    <CollapsiblePrimitive.CollapsibleTrigger
      data-slot="collapsible-trigger"
      {...props}
    />
  )
}

// 展开、收起怎么动：
//   fade（默认）  展开时淡入、往下落一点，不动高度 —— 下面的内容一步到位，再长的工具输出也不卡；收起不等动画，直接收
//   height        真的把高度拉开、收拢。只用在内容短的地方（侧栏里项目下面那几行）
const collapsibleMotion = {
  fade: "data-[state=open]:animate-in data-[state=open]:duration-200 data-[state=open]:ease-out-expo data-[state=open]:fade-in-0 data-[state=open]:slide-in-from-top-1",
  height:
    "overflow-hidden data-[state=closed]:animate-collapsible-up data-[state=closed]:duration-150 data-[state=open]:animate-collapsible-down data-[state=open]:duration-200 data-[state=open]:ease-glide",
}

function CollapsibleContent({
  className,
  motion = "fade",
  ...props
}: React.ComponentProps<typeof CollapsiblePrimitive.CollapsibleContent> & {
  motion?: keyof typeof collapsibleMotion
}) {
  return (
    <CollapsiblePrimitive.CollapsibleContent
      data-slot="collapsible-content"
      className={cn(collapsibleMotion[motion], className)}
      {...props}
    />
  )
}

export { Collapsible, CollapsibleTrigger, CollapsibleContent }
