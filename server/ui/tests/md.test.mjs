import test from 'node:test'
import assert from 'node:assert/strict'
import { md } from '../src/lib/md.ts'

test('parses standard http, file://, relative path, inline-code label, and balanced-paren links', () => {
  assert.equal(
    md('[Google](https://google.com)'),
    '<p><a href="https://google.com" target="_blank" rel="noopener noreferrer">Google</a></p>',
  )
  assert.equal(
    md('[Wiki](https://en.wikipedia.org/wiki/Go_(programming_language))'),
    '<p><a href="https://en.wikipedia.org/wiki/Go_(programming_language)" target="_blank" rel="noopener noreferrer">Wiki</a></p>',
  )
  assert.equal(
    md('[App.tsx](file:///Users/kaixin/workspace/tool/remote-claude/server/ui/src/App.tsx#L10-L20)'),
    '<p><a class="file-link" data-path="/Users/kaixin/workspace/tool/remote-claude/server/ui/src/App.tsx:10-20" role="button" tabindex="0">App.tsx</a></p>',
  )
  assert.equal(
    md('[`chat.go`](server/chat.go#L42)'),
    '<p><a class="file-link" data-path="server/chat.go:42" role="button" tabindex="0"><code>chat.go</code></a></p>',
  )
  assert.equal(
    md('[**粗体**](https://example.com/a)'),
    '<p><a href="https://example.com/a" target="_blank" rel="noopener noreferrer"><strong>粗体</strong></a></p>',
  )
  // 外层带括号包裹的链接
  assert.equal(
    md('（[md.ts](file:///a/md.ts)）'),
    '<p>（<a class="file-link" data-path="/a/md.ts" role="button" tabindex="0">md.ts</a>）</p>',
  )
  // 前方有未闭合 [ 时仍正确解析内层链接
  assert.equal(
    md('见 [说明 [App.tsx](file:///a/App.tsx)'),
    '<p>见 [说明 <a class="file-link" data-path="/a/App.tsx" role="button" tabindex="0">App.tsx</a></p>',
  )
  // 非法/危险 scheme 不变成链接
  const unsafe = md('[x](javascript:alert(1))')
  assert.ok(!unsafe.includes('<a '))
  assert.ok(unsafe.includes('[x](javascript:alert(1))'))
  // 括号内嵌套着真正链接时仍能解析内层链接
  const nestedAfterInvalid = md('[note](see [App.tsx](file:///a/App.tsx))')
  assert.ok(nestedAfterInvalid.includes('data-path="/a/App.tsx"'))
  const nestedAfterParen = md('[a](foo(bar[App.tsx](file:///a/App.tsx)')
  assert.ok(nestedAfterParen.includes('data-path="/a/App.tsx"'))
})

test('does not hang on unclosed streaming links or adversarial inputs (ReDoS regression)', () => {
  const cases = [
    '[App.tsx](file:///Users/kaixin/workspace/tool/remote-claude/server/ui/src/App.tsx',
    '[App.tsx](' + 'a'.repeat(100),
    '[App.tsx](' + 'a'.repeat(5000),
    '[App.tsx](' + 'a'.repeat(200) + ' trailing)',
    '[a](file:///Users/kaixin/workspace/foo(bar',
    '['.repeat(5000) + '](' + 'x'.repeat(5000),
    '[a](x'.repeat(2000),
    '[a](x(y)'.repeat(2000),
  ]
  for (const s of cases) {
    const t0 = performance.now()
    const html = md(s)
    const dt = performance.now() - t0
    assert.ok(typeof html === 'string' && html.length > 0)
    assert.ok(dt < 100, `md() took ${dt.toFixed(1)}ms on input len=${s.length}`)
  }
})

test('streaming prefix-by-prefix parse stays sub-millisecond per chunk', () => {
  const full =
    '核对了 [App.tsx](file:///Users/kaixin/workspace/tool/remote-claude/server/ui/src/App.tsx)、' +
    '[workflow-canvas.tsx](file:///Users/kaixin/workspace/tool/remote-claude/server/ui/src/components/workflow-canvas.tsx) 与 ' +
    '[Wiki](https://en.wikipedia.org/wiki/Go_(programming_language))。'
  const t0 = performance.now()
  for (let n = 1; n <= full.length; n++) {
    md(full.slice(0, n))
  }
  const totalMs = performance.now() - t0
  assert.ok(totalMs < 150, `full character-by-character streaming replay took ${totalMs.toFixed(1)}ms`)
})
