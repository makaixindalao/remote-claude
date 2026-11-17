// 输入框里光标在不在第一个 / 最后一个显示行上。自动换行折出来的行也算：只看 \n 的话，一长段话折成几行时按 ↑ 就直接翻历史了。
// 做法：照着输入框的排版摆一个看不见的 div，光标前后的字各包一个 span，看它们落在哪几行

const MIRROR = [
  'direction',
  'font-family',
  'font-size',
  'font-weight',
  'font-style',
  'font-variant',
  'font-stretch',
  'font-feature-settings',
  'font-kerning',
  'letter-spacing',
  'word-spacing',
  'line-height',
  'text-indent',
  'text-transform',
  'text-rendering',
  'tab-size',
  'white-space',
  'word-break',
  'overflow-wrap',
  'padding-left',
  'padding-right',
]

export function caretEdges(el: HTMLTextAreaElement, pos: number) {
  const s = getComputedStyle(el)
  const div = document.createElement('div')
  for (const p of MIRROR) div.style.setProperty(p, s.getPropertyValue(p))
  Object.assign(div.style, {
    position: 'absolute',
    top: '0',
    left: '-9999px',
    visibility: 'hidden',
    boxSizing: 'border-box',
    width: `${el.clientWidth}px`, // 含内边距、不含滚动条，折行宽度和输入框一样
    border: '0',
  })
  const before = div.appendChild(document.createElement('span'))
  const after = div.appendChild(document.createElement('span'))
  before.textContent = el.value.slice(0, pos)
  // 末尾垫一个零宽字符：以 \n 结尾时输入框里多出一个空行，div 里不垫就没有这一行
  after.textContent = el.value.slice(pos) + '​'
  document.body.appendChild(div)
  try {
    const rows = after.getClientRects()
    const caret = rows[0].top
    const same = (a: number) => Math.abs(a - caret) < rows[0].height / 2
    return { first: pos === 0 || same(before.getClientRects()[0].top), last: same(rows[rows.length - 1].top) }
  } finally {
    div.remove()
  }
}
