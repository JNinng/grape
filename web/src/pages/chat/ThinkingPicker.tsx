import { BrainIcon, CheckIcon } from 'lucide-react'
import {
  Popover,
  PopoverAnchor,
  PopoverContent,
} from '@/components/ui/popover'
import {
  THINKING_LEVELS,
  thinkingLevelLabel,
  type ThinkingLevel,
} from '../../agui/thinking'
import { useHoverPopover } from './useHoverPopover'

// ThinkingPicker 是输入框左侧的思考强度控件：触发器只呈现图标与当前档位
// 文字，悬浮（或聚焦后点开）弹出档位单选；选择即生效并关闭弹框。运行中
// 禁用，避免误解为对在途运行即时生效。
export function ThinkingPicker({
  value,
  onChange,
  disabled = false,
}: {
  value: ThinkingLevel
  onChange: (level: ThinkingLevel) => void
  disabled?: boolean
}) {
  const { open, setOpen, cancelClose, scheduleClose, handleTriggerFocus, handleContentAutoFocus } = useHoverPopover()

  const choose = (level: ThinkingLevel) => {
    onChange(level)
    cancelClose()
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
      {/* 用 Anchor 而非 Trigger：悬浮与点击都只负责「打开」，不做 Radix 的
          开合翻转——否则指针移到按钮上的那次 enter 会先打开、同一次点击
          再被判成第二次点击而关掉。 */}
      <PopoverAnchor asChild>
        <button
          type="button"
          disabled={disabled}
          aria-haspopup="dialog"
          aria-expanded={open}
          aria-label={`思考强度：${thinkingLevelLabel(value)}`}
          onMouseEnter={() => {
            if (!disabled) {
              cancelClose()
              setOpen(true)
            }
          }}
          onMouseLeave={scheduleClose}
          onFocus={disabled ? undefined : handleTriggerFocus}
          onClick={() => {
            if (!disabled) {
              cancelClose()
              setOpen(true)
            }
          }}
          title="思考强度（仅影响后续发送的消息）"
          className="flex h-9 shrink-0 cursor-pointer items-center gap-1.5 rounded-lg px-1.5 text-xs text-muted-foreground transition-colors select-none hover:bg-soft disabled:cursor-not-allowed disabled:opacity-50"
        >
          <BrainIcon aria-hidden className="size-4 shrink-0" />
          {thinkingLevelLabel(value)}
        </button>
      </PopoverAnchor>
      <PopoverContent
        side="top"
        align="start"
        sideOffset={6}
        aria-label="思考强度"
        className="w-40 p-1.5"
        onMouseEnter={cancelClose}
        onMouseLeave={scheduleClose}
        // 悬浮打开不抢焦点；键盘打开（触发器 :focus-visible 聚焦）时放行
        // 自动聚焦，焦点进入档位列表供方向键选择。
        onOpenAutoFocus={handleContentAutoFocus}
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
