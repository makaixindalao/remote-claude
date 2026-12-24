import { slashed } from './path'
import { hostPath } from '@/lib/host'

// 附件（见 ../../uploads.go）：对话输入框里粘贴、拖进来、点回形针选的文件和图片，选中就开始传，发消息时只带 id。
// 服务端把路径列在正文末尾的 <attachments> 里打进 TUI，claude 自己去读（图片用 Read 看）；
// 页面上（对话、会话记录）按同一段文字把附件显示回来（下半截）。终端页传完是直接把路径打进终端（views/terminal.tsx）

export type Uploaded = { id: string; name: string; size: number; path: string; image: boolean }

// 和 uploads.go 一致
export const MAX_FILE = 100 << 20
export const MAX_ATTACHMENTS = 20

// uploadFile 传一个文件（XHR：fetch 拿不到上传进度）
export function uploadFile(file: File, onProgress: (f: number) => void, signal?: AbortSignal) {
  return new Promise<Uploaded>((resolve, reject) => {
    const form = new FormData()
    form.append('file', file, file.name)
    const xhr = new XMLHttpRequest()
    xhr.open('POST', hostPath('/api/uploads')) // 传到现在看的那台机器上：读它的是那台上的 claude
    xhr.upload.onprogress = (e) => e.lengthComputable && onProgress(e.loaded / e.total)
    xhr.onload = () => {
      let data: { error?: string } & Partial<Uploaded> = {}
      try {
        data = JSON.parse(xhr.responseText)
      } catch {
        // 不是 JSON（被代理挡了之类），下面按状态码报
      }
      if (xhr.status === 401) {
        window.dispatchEvent(new Event('rcweb:unauthorized'))
        reject(new Error('登录已失效'))
      } else if (xhr.status >= 200 && xhr.status < 300 && data.id) resolve(data as Uploaded)
      else reject(new Error(data.error || `上传失败（${xhr.status}）`))
    }
    xhr.onerror = () => reject(new Error('上传失败：连不上服务器'))
    xhr.onabort = () => reject(new DOMException('已取消', 'AbortError'))
    signal?.addEventListener('abort', () => xhr.abort())
    xhr.send(form)
  })
}

// 去掉没发出去的附件：服务器上的也删掉
export const deleteUpload = (id: string) => fetch(hostPath(`/api/uploads/${id}`), { method: 'DELETE' }).catch(() => {})

// 粘贴的截图浏览器一律叫 image.png，几张放在一起分不清；按时间起个名
export function pastedName(file: File) {
  if (!/^image\.\w+$/.test(file.name)) return file
  const d = new Date()
  const p = (n: number) => String(n).padStart(2, '0')
  const stamp = `${d.getFullYear()}${p(d.getMonth() + 1)}${p(d.getDate())}-${p(d.getHours())}${p(d.getMinutes())}${p(d.getSeconds())}`
  return new File([file], `paste-${stamp}.${file.name.split('.').pop()}`, { type: file.type, lastModified: file.lastModified })
}

// ---- 显示：正文里的 <attachments> ----

// image：标了 (image)，模型直接看过（或能看）的图。id：还在上传目录里的，能取回原文件
export type AttachmentRef = { path: string; name: string; image: boolean; id?: string }

const TAG = /\s*<attachments>\n([\s\S]*?)\n<\/attachments>\s*/

// splitAttachments 把一条用户消息拆成打的字 + 附件；没有附件返回 null
export function splitAttachments(text: string): { text: string; files: AttachmentRef[] } | null {
  const m = TAG.exec(text)
  if (!m) return null
  const files: AttachmentRef[] = []
  for (const line of m[1].split('\n')) {
    const f = /^- (.+?)( \(image\))?$/.exec(line)
    if (!f) continue
    const path = slashed(f[1])
    files.push({ path, name: path.split('/').pop() || path, image: !!f[2], id: /\/uploads\/([0-9a-f]{16})\/[^/]+$/.exec(path)?.[1] })
  }
  const rest = [text.slice(0, m.index), text.slice(m.index + m[0].length)].filter((s) => s.trim()).join('\n')
  return { text: rest, files }
}

export const uploadURL = (id: string) => hostPath(`/api/uploads/${id}`)
export const previewURL = (id: string) => hostPath(`/api/uploads/${id}/preview`)
