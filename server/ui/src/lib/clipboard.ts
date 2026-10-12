// navigator.clipboard 只在安全上下文里有（https / localhost）；经别的地址打开时退回老办法：
// 临时选中一个隐藏的文本框再 execCommand('copy')，得在按键、点击这类用户操作里调。完了把焦点还回去（比如终端）
export async function copyText(text: string) {
  if (navigator.clipboard && window.isSecureContext) return navigator.clipboard.writeText(text)
  const back = document.activeElement as HTMLElement | null
  const ta = document.createElement('textarea')
  ta.value = text
  ta.readOnly = true
  ta.style.position = 'fixed'
  ta.style.opacity = '0'
  document.body.appendChild(ta)
  ta.select()
  const ok = document.execCommand('copy')
  ta.remove()
  back?.focus({ preventScroll: true })
  if (!ok) throw new Error('浏览器不让写剪贴板')
}
