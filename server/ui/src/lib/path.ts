// 路径在页面上一律按 / 认。Windows 机器给的是 C:\a\b（盘符后面、\\服务器\ 开头），先换成 C:/a/b；
// 别的系统上反斜杠可以是文件名的一部分，不动
export const slashed = (p: string) => (/^[A-Za-z]:[\\/]|^\\\\/.test(p) ? p.replace(/\\/g, '/') : p)

const isWin = (p: string) => /^[A-Za-z]:\//.test(p)

export const isAbs = (p: string) => p.startsWith('/') || isWin(slashed(p))

export const baseName = (p: string) => slashed(p).split('/').filter(Boolean).pop() ?? ''

// p 在 dir 下面时返回相对的那一截，就是 dir 时是空串，不在里面是 undefined。Windows 的路径不分大小写
export function relTo(dir: string, p: string): string | undefined {
  const d = slashed(dir).replace(/\/+$/, '')
  const s = slashed(p)
  const same = (a: string, b: string) => (isWin(s) ? a.toLowerCase() === b.toLowerCase() : a === b)
  if (same(s, d)) return ''
  return same(s.slice(0, d.length + 1), d + '/') ? s.slice(d.length + 1) : undefined
}

export const inDir = (dir: string, p: string) => relTo(dir, p) !== undefined
