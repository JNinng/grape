import { ChevronLeftIcon, ChevronRightIcon } from 'lucide-react'

// ForkNavigator 是分叉点的左右切换控件（‹ i/n ›）：只改主线选择并重
// 投影视图，不重跑模型。index/count 为选中项在分叉组内的位置（从 0 计），
// 越界侧按钮禁用；disabled 在运行中或切换请求在途时置真。
export function ForkNavigator({
  index,
  count,
  disabled = false,
  onPrev,
  onNext,
}: {
  index: number
  count: number
  disabled?: boolean
  onPrev: () => void
  onNext: () => void
}) {
  return (
    <span
      role="group"
      aria-label="分支切换"
      className="inline-flex items-center gap-0.5 rounded-md border border-border bg-card px-1 py-0.5 text-xs text-muted-foreground select-none"
    >
      <button
        type="button"
        aria-label="上一分支"
        disabled={disabled || index <= 0}
        onClick={onPrev}
        className="flex size-6 cursor-pointer items-center justify-center rounded text-muted-foreground transition-colors hover:bg-soft hover:text-foreground disabled:pointer-events-none disabled:opacity-40"
      >
        <ChevronLeftIcon aria-hidden className="size-3.5" />
      </button>
      <span className="px-0.5 tabular-nums">
        {index + 1}/{count}
      </span>
      <button
        type="button"
        aria-label="下一分支"
        disabled={disabled || index >= count - 1}
        onClick={onNext}
        className="flex size-6 cursor-pointer items-center justify-center rounded text-muted-foreground transition-colors hover:bg-soft hover:text-foreground disabled:pointer-events-none disabled:opacity-40"
      >
        <ChevronRightIcon aria-hidden className="size-3.5" />
      </button>
    </span>
  )
}
