import { useRef, useState } from 'react'
import { ChevronDownIcon, ChevronUpIcon } from 'lucide-react'
import { SelectItem, SelectSeparator } from '@/components/ui/select'
import type { Agent } from '@/lib/agents'
import type { ModelInfo } from '@/lib/api'
import { splitModels } from '@/lib/models'

// 模型下拉里的「更多」：常用的几个直接列出来，其余点「更多模型」才展开（怎么分见 lib/models.ts 的 splitModels）。
// Radix 的 Select 没有子菜单，所以「更多」本身是一个选项：选它不换模型、不关下拉，只把收起来的那些展开在它下面，
// 再选一次收起。下拉每次打开都从收起的状态开始。输入框下面的选择器和设置页的默认模型共用

const MORE = '__more__' // 不会和模型的 value 撞上

export function useModelSelect(agent: Agent, models: ModelInfo[], value: string, onChange: (v: string) => void) {
  const [open, setOpen] = useState(false)
  const [expanded, setExpanded] = useState(false)
  // 选了「更多」以后 Radix 紧接着会要求关下拉（见 handleSelect），那一次不理
  const keep = useRef(false)
  const { main, more } = splitModels(agent, models, value)
  return {
    main,
    more,
    expanded,
    // 展开到 <Select> 上（value 还是调用方自己给）：受控的 open，拦下「更多」这一项
    select: {
      open,
      onOpenChange(o: boolean) {
        if (!o && keep.current) {
          keep.current = false
          return
        }
        setOpen(o)
        if (o) setExpanded(false)
      },
      onValueChange(v: string) {
        if (v === MORE) {
          keep.current = true
          setExpanded((e) => !e)
          return
        }
        onChange(v)
      },
    },
  }
}

// 「更多模型（10）」那一项，前面带分隔线；展开着的时候写「收起」。没有收起来的就不显示
export function MoreModelsItem({ count, expanded }: { count: number; expanded: boolean }) {
  if (!count) return null
  return (
    <>
      <SelectSeparator />
      <SelectItem value={MORE} className="text-muted-foreground">
        {expanded ? <ChevronUpIcon className="size-4" /> : <ChevronDownIcon className="size-4" />}
        {expanded ? '收起' : `更多模型（${count}）`}
      </SelectItem>
    </>
  )
}
