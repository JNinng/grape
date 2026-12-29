import { useEffect, useState } from 'react'
import { BrainIcon, CheckIcon } from 'lucide-react'
import {
  Popover,
  PopoverContent,
  PopoverTrigger,
} from '@/components/ui/popover'
import {
  THINKING_LEVELS,
  thinkingLevelLabel,
  type ThinkingLevel,
} from '../../agui/thinking'

// ThinkingPicker 是输入框左侧的思考强度控件：触发器只呈现图标与当前档位
// 文字，点击弹出档位单选；选择即生效并关闭弹框。运行中禁用，避免误解为
// 对在途运行即时生效。
export function ThinkingPicker({
  value,
  onChange,
  disabled = false,
}: {
  value: ThinkingLevel
  onChange: (level: ThinkingLevel) => void
  disabled?: boolean
}) {
  const [open, setOpen] = useState(false)
  // 进入运行中时收起已打开的弹框：触发器禁用后无法再点开合。
  useEffect(() => {
    if (disabled) {
      setOpen(false)
    }
  }, [disabled])

  const choose = (level: ThinkingLevel) => {
    onChange(level)
    setOpen(false)
  }

  // radiogroup 的方向键导航：↑/↓ 在档位间移动焦点（roving tabindex，
  // 选中项可 Tab 到）。
  const handleRadioKeyDown = (event: React.KeyboardEvent<HTMLDivElement>) => {
    if (event.key !== 'ArrowDown' && event.key !== 'ArrowUp') {
      return
    }
    event.preventDefault()
    const buttons = Array.from(event.currentTarget.querySelectorAll<HTMLButtonElement>('button[role="radio"]'))
    const current = buttons.indexOf(document.activeElement as HTMLButtonElement)
    if (current === -1) {
      return
    }
    const next = event.key === 'ArrowDown' ? (current + 1) % buttons.length : (current - 1 + buttons.length) % buttons.length
    buttons[next]?.focus()
  }

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <button
          type="button"
          disabled={disabled}
          aria-label={`思考强度：${thinkingLevelLabel(value)}`}
          title="思考强度（仅影响后续发送的消息）"
          className="flex h-9 shrink-0 cursor-pointer items-center gap-1.5 rounded-lg px-1.5 text-xs text-muted-foreground transition-colors select-none hover:bg-soft disabled:cursor-not-allowed disabled:opacity-50"
        >
          <BrainIcon aria-hidden className="size-4 shrink-0" />
          {thinkingLevelLabel(value)}
        </button>
      </PopoverTrigger>
      <PopoverContent
        side="top"
        align="start"
        sideOffset={6}
        aria-label="思考强度"
        className="w-40 p-1.5"
      >
        <p className="px-2 py-1 text-xs text-muted-foreground">思考强度</p>
        <div role="radiogroup" aria-label="思考强度" className="space-y-0.5" onKeyDown={handleRadioKeyDown}>
          {THINKING_LEVELS.map((level) => {
            const selected = level.value === value
            return (
              <button
                key={level.value}
                type="button"
                role="radio"
                aria-checked={selected}
                tabIndex={selected ? 0 : -1}
                onClick={() => choose(level.value)}
                className={`flex w-full cursor-pointer items-center gap-2 rounded-md px-2 py-1.5 text-left text-sm transition-colors select-none hover:bg-soft ${
                  selected ? 'bg-brand-soft text-brand-text' : 'text-foreground'
                }`}
              >
                {level.label}
                {selected && <CheckIcon aria-hidden className="ml-auto size-3.5" />}
              </button>
            )
          })}
        </div>
      </PopoverContent>
    </Popover>
  )
}
