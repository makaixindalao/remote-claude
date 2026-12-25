import test from 'node:test'
import assert from 'node:assert/strict'
import fs from 'node:fs'
import { fileURLToPath } from 'node:url'
import { transformSync } from 'rolldown/utils'

// 只取 lib/workflow.ts 里和角色配置有关的两个纯函数来测，不加载它依赖的浏览器模块
const file = fileURLToPath(new URL('../src/lib/workflow.ts', import.meta.url))
const { code } = transformSync(file, fs.readFileSync(file, 'utf8').replace(/^import .*$/gm, ''), { lang: 'ts' })
const { rolesPatch, busyRoles } = await import('data:text/javascript,' + encodeURIComponent(code))

const ep = (agent, model, effort = 'high', permissionMode = 'plan') => ({ agent, model, effort, permissionMode })
const base = {
  pm: ep('claude', 'opus'),
  architect: ep('claude', undefined),
  developer: ep('claude', 'opus', 'high', 'acceptEdits'),
  reviewers: [
    { id: 'r1', name: 'A', enabled: true, role: ep('codex', 'x', 'high', 'read-only') },
    { id: 'r2', name: 'B', enabled: false, role: ep('agy', '') },
  ],
}

test('rolesPatch 只带改过的角色', () => {
  assert.equal(rolesPatch(base, base), null)
  // 没填和空串都是默认，不算改动
  assert.equal(rolesPatch(base, { ...base, architect: ep('claude', '') }), null)
  assert.deepEqual(rolesPatch(base, { ...base, developer: ep('codex', '', 'high', 'full-access') }), {
    developer: ep('codex', '', 'high', 'full-access'),
  })
  const reviewers = [base.reviewers[0], { ...base.reviewers[1], enabled: true }]
  assert.deepEqual(rolesPatch(base, { ...base, reviewers }), { reviewers })
})

test('busyRoles 认出正在执行的角色', () => {
  const idle = busyRoles({ status: 'executing', units: [{ id: 'u1', status: 'waiting_human' }] })
  assert.deepEqual([idle.pm, idle.architect, idle.developer, idle.reviewers.size], [false, false, false, 0])
  const busy = busyRoles({
    status: 'executing',
    channelActivity: { architect: '思考中' },
    units: [
      { id: 'u1', status: 'coding' },
      {
        id: 'u2',
        status: 'reviewing',
        rounds: [
          { reviews: [{ slotId: 'old', status: 'running' }] },
          { reviews: [{ slotId: 'r1', status: 'running' }, { slotId: 'r2', status: 'done' }] },
        ],
      },
    ],
  })
  assert.deepEqual([busy.pm, busy.architect, busy.developer, [...busy.reviewers]], [false, true, true, ['r1']])
  assert.equal(busyRoles({ status: 'executing', channelActivity: { u3: '处理你的消息' }, units: [{ id: 'u3', status: 'waiting_human' }] }).developer, true)
})
