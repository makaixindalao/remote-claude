// 检测思考过程或模型回复的正文是否以英文为主、需要译为简体中文。
// 先剥离围栏代码块、行内代码、Markdown 链接地址、裸 URL、文件路径与 HTML 标签，
// 再按自然英文词与汉字比例判定，避免把夹着代码或英文术语的中文回复误判成英文。

const INLINE_CODE_RE = /`+[^`\n]+`+/g
const MD_LINK_RE = /\[([^\]\n]+)\]\([^)\n]+\)/g
const URL_RE = /https?:\/\/\S+/gi
const PATH_RE =
  /(?:~|\.\.?)\/[\w@.-]+(?:\/[\w@.-]+)*(?::\d+(?:-\d+)?)?|\/(?:[\w@.-]+\/)+[\w@.-]+(?::\d+(?:-\d+)?)?|[\w@.-]+(?:\/[\w@.-]+){2,}(?::\d+(?:-\d+)?)?|[\w@.-]+\/[\w@.-]+\.[a-z0-9]{1,10}(?::\d+(?:-\d+)?)?/gi
const HTML_TAG_RE = /<\/?[a-zA-Z][a-zA-Z0-9_-]*(?:\s[^>]*)?>/g
const QUOTED_RE = /"[^"\n]{1,400}"|“[^”\n]{1,400}”|「[^」\n]{1,400}」/g
const CJK_RE = /[\u4e00-\u9fff\u3400-\u4dbf]/g
const OTHER_SCRIPT_RE = /[\u3040-\u30ff\uac00-\ud7af\u0400-\u04ff\u0600-\u06ff]/g
const EN_WORD_RE = /^[A-Za-z][a-z']+$/

// 线性剥除 Markdown 围栏代码块（``` 或 ~~~），避免高回溯正则
function stripFencedCode(src: string): string {
  const lines = src.split('\n')
  const out: string[] = []
  let inCode = false
  let fenceChar = ''
  let fenceLen = 0
  for (const line of lines) {
    const trimmed = line.replace(/\r$/, '')
    if (!inCode) {
      const m = /^[ \t]{0,3}(`{3,}|~{3,})(.*)$/.exec(trimmed)
      if (m && (m[1][0] !== '`' || !m[2].includes('`'))) {
        inCode = true
        fenceChar = m[1][0]
        fenceLen = m[1].length
        continue
      }
      out.push(trimmed)
    } else {
      const close = new RegExp(`^[ \\t]{0,3}${fenceChar === '`' ? '`' : '~'}{${fenceLen},}[ \\t]*$`)
      if (close.test(trimmed)) inCode = false
    }
  }
  return out.join('\n')
}

function countLanguageStats(text: string) {
  const cjk = (text.match(CJK_RE) ?? []).length
  const otherScript = (text.match(OTHER_SCRIPT_RE) ?? []).length
  let enWords = 0
  let enLetters = 0
  for (const tok of text.split(/[^A-Za-z0-9_']+/)) {
    if (!tok) continue
    // 只统计自然英文词（首字母大小写均可、其余小写），自动排除 API/JSON/useEffect/ViewToggles 等技术标识符
    if (EN_WORD_RE.test(tok)) {
      enWords++
      enLetters += tok.replace(/'/g, '').length
    }
  }
  return { cjk, otherScript, enWords, enLetters }
}

export function shouldTranslateToChinese(text: string): boolean {
  if (!text || text.trim().length < 12) return false
  const plain = stripFencedCode(text)
    .replace(INLINE_CODE_RE, ' ')
    .replace(MD_LINK_RE, '$1')
    .replace(URL_RE, ' ')
    .replace(PATH_RE, ' ')
    .replace(HTML_TAG_RE, ' ')

  const full = countLanguageStats(plain)
  if (full.enWords < 3 || full.enLetters < 12) return false
  if (full.otherScript > 0 && full.enWords <= full.otherScript * 1.5) return false
  if (full.cjk === 0) return true

  // 英文思考常整句引用用户的中文提问，中文回复也常引用英文报错：
  // 若引号外本身有足够正文，优先按引号外的叙述语言判定，避免被引用片段干扰
  const outside = countLanguageStats(plain.replace(QUOTED_RE, ' '))
  if (outside.enWords + outside.cjk >= 6) {
    if (outside.cjk === 0) return outside.enWords >= 3 && outside.enLetters >= 12
    return outside.enWords >= 6 && outside.enWords >= outside.cjk * 0.45
  }

  return full.enWords >= 6 && full.enWords >= full.cjk * 0.45
}
