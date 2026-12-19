import { useEffect, useState } from 'react'
import { Loader2Icon, MicIcon } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { VOICE_MAX_SECONDS, type VoiceInput } from '@/lib/voice'
import { cn } from '@/lib/utils'

// 输入框里的麦克风（lib/voice.ts）：点一下开始说，再点一下说完；说着的时候前面走着时间。
// 认出来的字是放进输入框、不直接发 —— 往哪放由用它的地方定（composer.tsx）

// 说了多久（秒）。只有这个按钮每秒重画一次，不牵连整个输入框
export function useElapsed(startedAt: number) {
  const [now, setNow] = useState(Date.now)
  useEffect(() => {
    if (!startedAt) return
    setNow(Date.now())
    const t = setInterval(() => setNow(Date.now()), 500)
    return () => clearInterval(t)
  }, [startedAt])
  return startedAt ? Math.max(0, Math.floor((now - startedAt) / 1000)) : 0
}

export const clock = (secs: number) => `${Math.floor(secs / 60)}:${String(secs % 60).padStart(2, '0')}`

export function VoiceButton({ voice, disabled }: { voice: VoiceInput; disabled?: boolean }) {
  const { phase } = voice
  const recording = phase === 'recording'
  const secs = useElapsed(recording ? voice.startedAt : 0)
  const label = recording ? '说完了，点一下（Esc 取消）' : phase === 'transcribing' ? '识别中…点一下取消' : phase === 'starting' ? '等麦克风…点一下取消' : '语音输入'
  return (
    <>
      {recording && (
        <span className="flex items-center gap-1.5 text-xs text-destructive tabular-nums" aria-hidden>
          <span className="size-1.5 rounded-full bg-destructive motion-safe:animate-pulse" />
          {clock(secs)}
          {/* 快到头了说一声：到点会自己停下来去识别 */}
          {secs >= VOICE_MAX_SECONDS - 30 && <span className="text-muted-foreground">/ {clock(VOICE_MAX_SECONDS)}</span>}
        </span>
      )}
      <Button
        size="icon-sm"
        variant={recording ? 'destructive' : 'ghost'}
        className={cn('shrink-0', !recording && 'text-muted-foreground')}
        disabled={disabled && phase === 'idle'}
        onMouseDown={(e) => e.preventDefault()} // 别抢走输入框的焦点：字要放到光标那里
        onClick={voice.toggle}
        aria-label={label}
        aria-pressed={recording}
        title={phase === 'idle' ? '语音输入：点一下开始说，再点一下说完，认出来的字放进输入框' : label}
      >
        {phase === 'starting' || phase === 'transcribing' ? <Loader2Icon className="animate-spin" /> : <MicIcon />}
      </Button>
    </>
  )
}
