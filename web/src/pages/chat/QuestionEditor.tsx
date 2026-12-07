import { useEffect, useRef } from 'react'
import { SendIcon, XIcon } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Textarea } from '@/components/ui/textarea'

// QuestionEditor 是用户提问的行内编辑态：替换原气泡渲染，原文预填、
// 光标落在文末；Enter 发送、Shift+Enter 换行、Esc 取消。高度随内容
// 自适应（封顶内部滚动），与底部输入框同口径。
export function QuestionEditor({
  value,
  busy = false,
  onChange,
  onSubmit,
  onCancel,
}: {
  value: string
  busy?: boolean
  onChange: (text: string) => void
  onSubmit: () => void
  onCancel: () => void
}) {
  const ref = useRef<HTMLTextAreaElement | null>(null)

  // 挂载即聚焦并把光标移到文末：编辑从原文续写，不从行首覆盖。
  useEffect(() => {
    const el = ref.current
    if (el === null) {
      return
    }
    el.focus()
    el.setSelectionRange(el.value.length, el.value.length)
    el.style.height = 'auto'
    el.style.height = `${Math.min(el.scrollHeight, 160)}px`
  }, [])

  const grow = () => {
    const el = ref.current
    if (el !== null) {
      el.style.height = 'auto'
      el.style.height = `${Math.min(el.scrollHeight, 160)}px`
    }
  }

  return (
    <div className="flex w-full max-w-[85%] items-end rounded-2xl border border-ring bg-card p-2 shadow-xs focus-within:ring-2 focus-within:ring-ring">
      <Textarea
        ref={ref}
        aria-label="编辑提问"
        rows={2}
        className="max-h-40 min-h-9 flex-1 resize-none border-0 bg-transparent px-2 py-1.5 text-sm leading-relaxed shadow-none focus-visible:border-0 focus-visible:ring-0"
        value={value}
        onChange={(e) => {
          onChange(e.target.value)
          grow()
        }}
        onKeyDown={(e) => {
          // IME 组合中的 Enter 是候选确认，不作为提交。
          if (e.nativeEvent.isComposing || e.keyCode === 229) {
            return
          }
          if (e.key === 'Enter' && !e.shiftKey) {
            e.preventDefault()
            onSubmit()
          }
          if (e.key === 'Escape') {
            e.preventDefault()
            onCancel()
          }
        }}
      />
      <Button
        type="button"
        size="icon-sm"
        aria-label="发送编辑后的提问"
        disabled={busy || value.trim() === ''}
        onClick={onSubmit}
      >
        <SendIcon aria-hidden className="size-4" />
      </Button>
      <Button type="button" size="icon-sm" variant="ghost" aria-label="取消编辑" onClick={onCancel}>
        <XIcon aria-hidden className="size-4" />
      </Button>
    </div>
  )
}
