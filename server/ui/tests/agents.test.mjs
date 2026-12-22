import test from 'node:test'
import assert from 'node:assert/strict'
import fs from 'node:fs'
import { registerHooks } from 'node:module'
import { fileURLToPath, pathToFileURL } from 'node:url'
import path from 'node:path'
import { transformSync } from 'rolldown/utils'

const srcDir = fileURLToPath(new URL('../src', import.meta.url))

const STUB_MODULES = {
  'rcweb:api-stub': 'export const api = () => { throw new Error("stub") };',
  'rcweb:host-stub': 'export const HOST = ""; export const hostHash = (h) => h;',
  'rcweb:ui-stub': `
    const noop = () => null;
    export const DiffStat = noop;
    export const DiffView = noop;
    export const Markdown = noop;
    export const openFile = noop;
    export const cn = (...a) => a.filter(Boolean).join(" ");
    export const AgentMark = noop;
    export const AttachmentTray = noop;
    export const DropOverlay = noop;
    export const useAttachments = noop;
    export const useFileDrop = noop;
    export const MoreModelsItem = noop;
    export const useModelSelect = noop;
    export const QuickBar = noop;
    export const Badge = noop;
    export const Button = noop;
    export const Select = noop;
    export const SelectContent = noop;
    export const SelectItem = noop;
    export const SelectSeparator = noop;
    export const SelectTrigger = noop;
    export const Sheet = noop;
    export const SheetContent = noop;
    export const SheetDescription = noop;
    export const SheetHeader = noop;
    export const SheetTitle = noop;
    export const SheetTrigger = noop;
    export const Switch = noop;
    export const Textarea = noop;
    export const VoiceButton = noop;
    export const caretEdges = noop;
    export const loadDraft = () => "";
    export const saveDraft = noop;
    export const usePane = noop;
    export const useVoiceConfig = noop;
    export const useVoiceInput = noop;
  `,
}

const UI_STUB_SPECIFIERS = new Set([
  '@/components/diff-view',
  '@/components/markdown',
  '@/lib/file-panel',
  '@/lib/utils',
  '@/components/agent-mark',
  '@/components/attachments',
  '@/components/model-options',
  '@/components/quick-commands',
  '@/components/ui/badge',
  '@/components/ui/button',
  '@/components/ui/select',
  '@/components/ui/sheet',
  '@/components/ui/switch',
  '@/components/ui/textarea',
  '@/components/voice-button',
  '@/lib/caret',
  '@/lib/drafts',
  '@/lib/panes',
  '@/lib/voice',
])

// Resolve Vite `@/` path alias, transpile `.tsx` components on the fly, and stub browser-only modules
registerHooks({
  resolve(specifier, context, nextResolve) {
    if (specifier === '@/lib/api') {
      return { url: 'rcweb:api-stub', shortCircuit: true }
    }
    if (specifier === '@/lib/host') {
      return { url: 'rcweb:host-stub', shortCircuit: true }
    }
    if (UI_STUB_SPECIFIERS.has(specifier)) {
      return { url: 'rcweb:ui-stub', shortCircuit: true }
    }
    if (specifier.startsWith('@/')) {
      const base = path.join(srcDir, specifier.slice(2))
      const target =
        base.endsWith('.ts') || base.endsWith('.tsx')
          ? base
          : fs.existsSync(`${base}.ts`)
            ? `${base}.ts`
            : `${base}.tsx`
      return { url: pathToFileURL(target).href, shortCircuit: true }
    }
    return nextResolve(specifier, context)
  },
  load(url, context, nextLoad) {
    if (url in STUB_MODULES) {
      return { format: 'module', source: STUB_MODULES[url], shortCircuit: true }
    }
    if (url.endsWith('.tsx')) {
      const filePath = fileURLToPath(url)
      const sourceText = fs.readFileSync(filePath, 'utf8')
      const { code } = transformSync(filePath, sourceText)
      return { format: 'module', source: code, shortCircuit: true }
    }
    return nextLoad(url, context)
  },
})

const {
  AGENTS,
  agentOf,
  hasChat,
  agentLabel,
  agentModes,
  modeHint,
  defaultMode,
  dangerMode,
  termPrefix,
} = await import('../src/lib/agents.ts')
const { agentColor, modeColor } = await import('../src/lib/palette.ts')
const { modelName, optionName, sameModel } = await import('../src/lib/models.ts')
const { sessionNameToken, termName } = await import('../src/lib/route.ts')
const {
  WORKFLOW_AGENTS,
  OMP_WORKFLOW_EFFORTS,
  defaultGuardianConfig,
  effortLevelsForAgent,
  effortsForAgent,
  readOnlyModeForAgent,
  roleDefaultModeForAgent,
  sanitizeEffortForAgent,
} = await import('../src/lib/workflow.ts')
const { CANONICAL_TOOL_NAMES, parseWorkflowTool, toolSummary } = await import('../src/components/tool-view.tsx')
const { liveModePolicy } = await import('../src/components/composer.tsx')

test('AGENTS contract covers all 6 CLIs with exact labels, chat support, and tmux prefixes', () => {
  assert.deepEqual(AGENTS, ['claude', 'codex', 'grok', 'agy', 'omp', 'opencode'])

  assert.deepEqual(agentLabel, {
    claude: 'Claude',
    codex: 'Codex',
    grok: 'Grok',
    agy: 'Antigravity',
    omp: 'OMP',
    opencode: 'OpenCode',
  })

  for (const a of AGENTS) {
    assert.equal(agentOf(a), a)
  }
  assert.equal(agentOf(''), 'claude')
  assert.equal(agentOf(undefined), 'claude')
  assert.equal(agentOf(null), 'claude')
  assert.equal(agentOf('unknown'), 'claude')

  assert.equal(hasChat('claude'), true)
  assert.equal(hasChat('codex'), true)
  assert.equal(hasChat('grok'), false)
  assert.equal(hasChat('agy'), true)
  assert.equal(hasChat('omp'), true)
  assert.equal(hasChat('opencode'), true)

  assert.deepEqual(termPrefix, {
    claude: 'cc',
    codex: 'cx',
    grok: 'gk',
    agy: 'ag',
    omp: 'om',
    opencode: 'oc',
  })
  // Every prefix must be unique so session-name inference is unambiguous
  assert.equal(new Set(Object.values(termPrefix)).size, AGENTS.length)
})

test('permission modes, hints, defaults, and danger modes match backend contract for all 6 agents', () => {
  assert.deepEqual(agentModes.omp, ['write', 'always-ask-cached', 'always-ask', 'yolo'])
  assert.deepEqual(agentModes.opencode, ['build', 'plan', 'auto'])

  assert.deepEqual(defaultMode, {
    claude: 'default',
    codex: 'ask-for-approval',
    grok: 'default',
    agy: 'auto',
    omp: 'write',
    opencode: 'build',
  })

  assert.deepEqual(dangerMode, {
    claude: 'bypassPermissions',
    codex: 'full-access',
    grok: 'bypassPermissions',
    agy: 'bypassPermissions',
    omp: 'yolo',
    opencode: 'auto',
  })

  for (const a of AGENTS) {
    assert.ok(agentModes[a].includes(defaultMode[a]), `${a} defaultMode must be in agentModes`)
    assert.ok(agentModes[a].includes(dangerMode[a]), `${a} dangerMode must be in agentModes`)
  }

  // Every omp & opencode mode has a localized Chinese hint
  for (const m of agentModes.omp) {
    assert.ok(typeof modeHint.omp[m] === 'string' && modeHint.omp[m].length > 0, `missing omp hint for ${m}`)
  }
  for (const m of agentModes.opencode) {
    assert.ok(typeof modeHint.opencode[m] === 'string' && modeHint.opencode[m].length > 0, `missing opencode hint for ${m}`)
  }
})

test('palette defines color tokens for all 6 agents and all permission modes', () => {
  assert.deepEqual(agentColor, {
    claude: 'var(--rc-spark)',
    codex: 'var(--rc-agent-codex)',
    grok: 'var(--rc-agent-grok)',
    agy: 'var(--rc-agent-agy)',
    omp: 'var(--rc-agent-omp)',
    opencode: 'var(--rc-agent-opencode)',
  })

  // Every permission mode of every agent has an entry in modeColor
  for (const a of AGENTS) {
    for (const m of agentModes[a]) {
      assert.ok(typeof modeColor[m] === 'string' && modeColor[m].length > 0, `missing modeColor for ${a}:${m}`)
    }
  }
  assert.equal(modeColor.write, 'var(--rc-mode-edits)')
  assert.equal(modeColor['always-ask-cached'], 'var(--rc-mode-auto)')
  assert.equal(modeColor['always-ask'], 'var(--muted-foreground)')
  assert.equal(modeColor.yolo, 'var(--rc-error)')
  assert.equal(modeColor.build, 'var(--muted-foreground)')
  assert.equal(modeColor.plan, 'var(--rc-mode-plan)')
  assert.equal(modeColor.auto, 'var(--rc-mode-auto)')
})

test('model helpers handle provider/model IDs for omp and opencode cleanly', () => {
  const catalog = {
    models: [
      { value: 'google-ai-plan/gemini-4-neon', displayName: 'Gemini 4 Neon' },
      { value: 'anthropic/claude-sonnet-4-5', displayName: 'Claude Sonnet 4.5 (Anthropic)', resolvedModel: 'claude-sonnet-4-5' },
    ],
  }
  assert.equal(modelName('google-ai-plan/gemini-4-neon', catalog), 'Gemini 4 Neon')
  assert.equal(modelName('anthropic/claude-sonnet-4-5', catalog), 'Claude Sonnet 4.5 (Anthropic)')
  assert.equal(modelName('gemini-4-neon', catalog), 'Gemini 4 Neon')
  assert.equal(optionName(catalog.models[0]), 'Gemini 4 Neon')
  assert.equal(optionName(catalog.models[1]), 'Claude Sonnet 4.5 (Anthropic)')

  assert.equal(sameModel('anthropic/claude-sonnet-4-5', 'claude-sonnet-4-5'), true)
  assert.equal(sameModel('openai/gpt-5', 'openrouter/gpt-5'), false)
})

test('workflow helpers and defaultGuardianConfig assign strict read-only and developer modes for all workflow agents', () => {
  assert.deepEqual(WORKFLOW_AGENTS, ['claude', 'codex', 'agy', 'omp', 'opencode'])

  assert.equal(readOnlyModeForAgent('claude'), 'dontAsk')
  assert.equal(readOnlyModeForAgent('codex'), 'read-only')
  assert.equal(readOnlyModeForAgent('agy'), 'plan')
  assert.equal(readOnlyModeForAgent('omp'), 'always-ask')
  assert.equal(readOnlyModeForAgent('opencode'), 'plan')

  assert.equal(defaultGuardianConfig().role.agent, 'claude')
  assert.equal(defaultGuardianConfig().role.permissionMode, 'dontAsk')
  assert.equal(defaultGuardianConfig({ enabled: true, role: { agent: 'codex' } }).role.permissionMode, 'read-only')
  assert.equal(defaultGuardianConfig({ enabled: true, role: { agent: 'agy' } }).role.permissionMode, 'plan')
  assert.equal(defaultGuardianConfig({ enabled: true, role: { agent: 'omp' } }).role.permissionMode, 'always-ask')
  assert.equal(defaultGuardianConfig({ enabled: true, role: { agent: 'opencode' } }).role.permissionMode, 'plan')

  // Developer roles never default to read-only / plan modes; omp defaults to yolo so developer runs autonomously
  assert.equal(roleDefaultModeForAgent('omp', true), 'yolo')
  assert.equal(roleDefaultModeForAgent('omp', false), 'always-ask')
  for (const a of WORKFLOW_AGENTS) {
    const devMode = roleDefaultModeForAgent(a, true)
    assert.ok(agentModes[a].includes(devMode), `dev default mode ${devMode} must be valid for ${a}`)
    assert.notEqual(devMode, 'plan')
    assert.notEqual(devMode, 'read-only')

    const roMode = roleDefaultModeForAgent(a, false)
    assert.ok(agentModes[a].includes(roMode), `role default mode ${roMode} must be valid for ${a}`)
  }
})

test('sessionNameToken and termName avoid OpenCode prefix collisions and handle short IDs safely', () => {
  // OpenCode ses_<timestamp><random-base62> IDs share the first 8 chars when created close together
  const idA = 'ses_2e4f1a8b9c0dAAAA1111'
  const idB = 'ses_2e4f1a8b9c0dBBBB2222'
  assert.equal(sessionNameToken(idA), 'AAAA1111')
  assert.equal(sessionNameToken(idB), 'BBBB2222')
  assert.notEqual(sessionNameToken(idA), sessionNameToken(idB))
  assert.equal(termName('/work/demo', idA, 'opencode'), 'oc-demo-AAAA1111')
  assert.equal(termName('/work/demo', idB, 'opencode'), 'oc-demo-BBBB2222')

  // Short IDs (< 8 chars) and exact 8-char ses_ IDs do not throw or truncate wrongly
  assert.equal(sessionNameToken('abc'), 'abc')
  assert.equal(sessionNameToken('ses_123'), 'ses_123')
  assert.equal(sessionNameToken('ses_1234'), 'ses_1234')
  assert.equal(termName('/work/demo', 'abc', 'omp'), 'om-demo-abc')

  // Standard UUIDs keep their first 8 chars
  const uuid = '550e8400-e29b-41d4-a716-446655440000'
  assert.equal(sessionNameToken(uuid), '550e8400')
  assert.equal(termName('/work/demo', uuid, 'claude'), 'cc-demo-550e8400')
  assert.equal(termName('/work/demo', undefined, 'omp'), 'om-demo')
})

test('workflow effort helpers align omp effort list and exclude unsupported max', () => {
  assert.deepEqual([...OMP_WORKFLOW_EFFORTS], ['off', 'minimal', 'low', 'medium', 'high', 'xhigh', 'auto'])
  assert.deepEqual([...effortLevelsForAgent('omp')], ['off', 'minimal', 'low', 'medium', 'high', 'xhigh', 'auto'])
  assert.equal(effortLevelsForAgent('omp').includes('max'), false)

  const ompOpts = effortsForAgent('omp').map((e) => e.value)
  assert.deepEqual(ompOpts, ['__default__', 'off', 'minimal', 'low', 'medium', 'high', 'xhigh', 'auto'])
  assert.equal(effortsForAgent('codex').some((e) => e.value === 'max'), false)
  assert.equal(effortsForAgent('claude').some((e) => e.value === 'max'), true)

  assert.equal(sanitizeEffortForAgent('omp', 'max', 'xhigh'), 'xhigh')
  assert.equal(sanitizeEffortForAgent('omp', 'max', 'high'), 'high')
  assert.equal(sanitizeEffortForAgent('omp', 'auto'), 'auto')
  assert.equal(sanitizeEffortForAgent('claude', 'auto'), '')
  assert.equal(defaultGuardianConfig({ enabled: true, role: { agent: 'omp', effort: 'max' } }).role.effort, 'high')
})

test('tool-view maps OpenCode v2 subagent to Agent and extracts agent/prompt/description cleanly', () => {
  assert.equal(CANONICAL_TOOL_NAMES.subagent, 'Agent')
  assert.equal(CANONICAL_TOOL_NAMES.task, 'Agent')
  assert.equal(CANONICAL_TOOL_NAMES.invoke_subagent, 'Agent')

  const p1 = parseWorkflowTool('subagent', JSON.stringify({ agent: 'explore', prompt: 'Inspect routing table' }))
  assert.equal(p1.canonicalName, 'Agent')
  assert.equal(p1.summary, 'explore · Inspect routing table')

  const p2 = parseWorkflowTool('subagent', JSON.stringify({ subagent_type: 'general', description: 'Run regression tests', prompt: 'Full prompt' }))
  assert.equal(p2.canonicalName, 'Agent')
  assert.equal(p2.summary, 'general · Run regression tests')

  const p3 = parseWorkflowTool('subagent', JSON.stringify({ agent: 'explore' }))
  assert.equal(p3.canonicalName, 'Agent')
  assert.equal(p3.summary, 'explore')

  // Truncated JSON from backend 220-char limit still extracts agent + prompt cleanly
  const p4 = parseWorkflowTool('subagent', '{"agent":"explore","prompt":"Find all callers of termName...')
  assert.equal(p4.canonicalName, 'Agent')
  assert.equal(p4.summary, 'explore · Find all callers of termName...')

  assert.equal(toolSummary('Agent', { agent: 'explore', prompt: 'Check routes' }), 'explore')
  assert.equal(toolSummary('Agent', { description: 'Check routes', agent: 'explore' }), 'Check routes')
})

test('liveModePolicy disables immutable mode switches in live chat while keeping StartComposer fully selectable', () => {
  // StartComposer (isLive = false): all modes selectable for every agent
  for (const a of AGENTS) {
    for (const m of agentModes[a]) {
      const p = liveModePolicy(a, m, false)
      assert.equal(p.locked, false)
      assert.equal(p.disabledModes.size, 0)
    }
  }

  // OpenCode live chat: auto is locked (cannot switch out to build/plan); build/plan disables selecting auto
  const ocAuto = liveModePolicy('opencode', 'auto', true)
  assert.equal(ocAuto.locked, true)
  assert.ok(ocAuto.lockReason)
  assert.equal(ocAuto.disabledModes.has('build'), true)
  assert.equal(ocAuto.disabledModes.has('plan'), true)
  assert.equal(ocAuto.disabledModes.has('auto'), false)

  const ocBuild = liveModePolicy('opencode', 'build', true)
  assert.equal(ocBuild.locked, false)
  assert.equal(ocBuild.disabledModes.has('auto'), true)
  assert.equal(ocBuild.disabledModes.has('plan'), false)

  // OMP live chat: approval mode is immutable mid-session
  const ompWrite = liveModePolicy('omp', 'write', true)
  assert.equal(ompWrite.locked, true)
  assert.ok(ompWrite.lockReason)
  assert.equal(ompWrite.disabledModes.has('write'), false)
  assert.equal(ompWrite.disabledModes.has('yolo'), true)
  assert.equal(ompWrite.disabledModes.has('always-ask'), true)
  assert.equal(ompWrite.disabledModes.has('always-ask-cached'), true)

  // Agy live chat: bypassPermissions cannot be entered or exited live
  const agyBypass = liveModePolicy('agy', 'bypassPermissions', true)
  assert.equal(agyBypass.locked, true)
  assert.equal(agyBypass.disabledModes.has('auto'), true)
  assert.equal(agyBypass.disabledModes.has('bypassPermissions'), false)

  const agyAuto = liveModePolicy('agy', 'auto', true)
  assert.equal(agyAuto.locked, false)
  assert.equal(agyAuto.disabledModes.has('bypassPermissions'), true)
  assert.equal(agyAuto.disabledModes.has('plan'), false)
})
