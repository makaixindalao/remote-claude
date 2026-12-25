import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectSeparator, SelectTrigger, SelectValue } from '@/components/ui/select'
import { MoreModelsItem, useModelSelect } from '@/components/model-options'
import { useCatalog } from '@/hooks/use-catalog'
import { useData } from '@/hooks/use-data'
import { agentLabel, agentModes, type Agent } from '@/lib/agents'
import { modelName, optionName, sameModel } from '@/lib/models'
import { cn } from '@/lib/utils'
import {
  effortsForAgent,
  pickableWorkflowAgents,
  readOnlyModeForAgent,
  roleDefaultModeForAgent,
  sanitizeEffortForAgent,
  type RoleEndpoint,
} from '@/lib/workflow'

// 编排角色的 CLI / 模型 / 推理强度 / 权限档位，设置页和任务里的「更换角色模型」共用。
// kind：developer 不能选只读档位；reviewer 固定只读，不显示权限档位
export function RoleFields({
  kind = 'role',
  project,
  value,
  className,
  onChange,
}: {
  kind?: 'role' | 'developer' | 'reviewer'
  project: string
  value: RoleEndpoint
  className?: string
  onChange: (patch: Partial<RoleEndpoint>) => void
}) {
  const { agents } = useData()
  const modes = agentModes[value.agent].filter(
    (m) => (value.agent === 'agy' ? m !== 'default' : true) && (kind !== 'developer' || (m !== 'plan' && m !== 'read-only')),
  )
  return (
    <div className={cn('grid gap-2.5', kind === 'reviewer' ? 'sm:grid-cols-3' : 'sm:grid-cols-4', className)}>
      <div className="min-w-0 space-y-1">
        <Label className="text-xs text-muted-foreground">CLI</Label>
        <Select
          value={value.agent}
          onValueChange={(v) => {
            const a = v as Agent
            onChange({
              agent: a,
              model: '',
              effort: sanitizeEffortForAgent(a, value.effort, 'xhigh'),
              permissionMode: kind === 'reviewer' ? readOnlyModeForAgent(a) : roleDefaultModeForAgent(a, kind === 'developer'),
            })
          }}
        >
          <SelectTrigger className="h-8 w-full text-xs">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {pickableWorkflowAgents(agents, value.agent).map((a) => (
              <SelectItem key={a} value={a}>
                {agentLabel[a]}
                {!agents.includes(a) && '（已关闭）'}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>
      <div className="min-w-0 space-y-1">
        <Label className="text-xs text-muted-foreground">模型</Label>
        <ModelSelect agent={value.agent} project={project} value={value.model ?? ''} onChange={(m) => onChange({ model: m })} />
      </div>
      <div className="min-w-0 space-y-1">
        <Label className="text-xs text-muted-foreground">推理强度</Label>
        <Select value={value.effort || '__default__'} onValueChange={(v) => onChange({ effort: v === '__default__' ? '' : v })}>
          <SelectTrigger className="h-8 w-full text-xs">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {effortsForAgent(value.agent).map((e) => (
              <SelectItem key={e.value} value={e.value}>
                {e.label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>
      {kind !== 'reviewer' && (
        <div className="min-w-0 space-y-1">
          <Label className="text-xs text-muted-foreground">权限档位</Label>
          <Select value={value.permissionMode || modes[0]} onValueChange={(v) => onChange({ permissionMode: v })}>
            <SelectTrigger className="h-8 w-full text-xs">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {modes.map((m) => (
                <SelectItem key={m} value={m}>
                  {m}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
      )}
    </div>
  )
}

const DEFAULT_MODEL = '__default__' // Select 的选项值不能是空串；存的时候还是空串（= CLI 自己的默认）

// 模型下拉：选项是这台机器上那个 CLI 报的模型（/api/catalog，和输入框下面、设置 → 对话用的是同一份），
// 常用的几个直接列，其余收在「更多」里（components/model-options.tsx）。目录里的 default 不单列，并进最上面的「默认」。
// 存的值可能是全名（预设里的 claude-fable-5-2），目录里那一项却是别名（fable）：按全名认出是哪一项来打勾，存的值不动；
// 认不出来的（这台机器的 CLI 没报这个模型）也列出来，不然下拉里看不到现在选的是什么
export function ModelSelect({ agent, project, value, onChange }: { agent: Agent; project: string; value: string; onChange: (v: string) => void }) {
  const catalog = useCatalog(project, agent)
  const all = catalog?.models ?? []
  const def = all.find((m) => m.value === 'default')
  const models = all.filter((m) => m.value !== 'default')
  const isDefault = !value || value === 'default'
  const match = isDefault
    ? undefined
    : (models.find((m) => m.value === value) ?? models.find((m) => !!m.resolvedModel && sameModel(m.resolvedModel, value)))
  const selected = isDefault ? DEFAULT_MODEL : (match?.value ?? value)
  const picker = useModelSelect(agent, models, selected, (v) => onChange(v === DEFAULT_MODEL ? '' : v))
  const defName = def ? optionName(def) : ''
  const label = isDefault ? `默认${defName ? `（${defName}）` : ''}` : match ? optionName(match) : modelName(value, catalog)
  return (
    <Select value={selected} {...picker.select}>
      <SelectTrigger className="h-8 w-full text-xs">
        <SelectValue>
          <span className="truncate">{label}</span>
        </SelectValue>
      </SelectTrigger>
      <SelectContent>
        <ModelOption value={DEFAULT_MODEL} title="默认" hint={defName ? `${agentLabel[agent]} 自己的默认：${defName}` : `${agentLabel[agent]} 自己的默认模型`} />
        <SelectSeparator />
        {picker.main.map((m) => (
          <ModelOption key={m.value} value={m.value} title={optionName(m)} hint={m.description} />
        ))}
        {!catalog && <div className="px-2.5 py-2 text-xs text-muted-foreground">正在问 {agentLabel[agent]} 有哪些模型…</div>}
        {catalog && !models.length && <div className="px-2.5 py-2 text-xs text-muted-foreground">这台机器上的 {agentLabel[agent]} 没报模型列表</div>}
        {!isDefault && !match && <ModelOption value={value} title={modelName(value, catalog)} hint="这台机器上的 CLI 没报这个模型" />}
        <MoreModelsItem count={picker.more.length} expanded={picker.expanded} />
        {picker.expanded && picker.more.map((m) => <ModelOption key={m.value} value={m.value} title={optionName(m)} hint={m.description} />)}
      </SelectContent>
    </Select>
  )
}

function ModelOption({ value, title, hint }: { value: string; title: string; hint?: string }) {
  return (
    <SelectItem value={value}>
      <span className="grid">
        <span>{title}</span>
        {hint && <span className="text-xs text-muted-foreground">{hint}</span>}
      </span>
    </SelectItem>
  )
}
