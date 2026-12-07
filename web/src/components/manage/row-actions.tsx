import { useRef, useState } from 'react'
import { MoreHorizontalIcon } from 'lucide-react'
import { Button } from '@/components/ui/button'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'

// RowActionInfo 是弹框顶部的行摘要字段：label 为展示名，value 为该行的
// 字段值（空值出占位横线）。
export interface RowActionInfo {
  label: string
  value: string
}

// RowActionItem 是菜单动作项：destructive 渲染红色（删除类动作）；
// disabled 禁用该项（如对自身租户的停用/恢复/删除），title 说明禁用原因。
export interface RowActionItem {
  label: string
  onSelect: () => void
  destructive?: boolean
  disabled?: boolean
  title?: string
}

// RowActionsMenu 是行内操作按钮：悬停即弹出、移出按钮与弹框 150ms 后
// 收起（点击/键盘开合不受影响），顶部按 info 展示行摘要。modal={false}：
// modal 打开时触发钮 pointer-events:none，指针停留会反复触发 mouseleave /
// mouseenter 造成显隐抖动。弹框经 portal 渲染，不被 sticky 操作列裁剪。
export function RowActionsMenu({ rowLabel, info, actions }: {
  rowLabel: string
  info?: RowActionInfo[]
  actions: RowActionItem[]
}) {
  const [open, setOpen] = useState(false)
  const closeTimer = useRef<number | undefined>(undefined)
  // 悬停打开与关闭对称延时：鼠标横扫操作列时不连环闪弹菜单。
  const openTimer = useRef<number | undefined>(undefined)

  const OPEN_DELAY_MS = 150

  const scheduleClose = () => {
    window.clearTimeout(closeTimer.current)
    closeTimer.current = window.setTimeout(() => setOpen(false), 150)
  }
  const cancelClose = () => {
    window.clearTimeout(closeTimer.current)
  }
  const scheduleOpen = () => {
    window.clearTimeout(openTimer.current)
    openTimer.current = window.setTimeout(() => setOpen(true), OPEN_DELAY_MS)
  }
  const cancelOpen = () => {
    window.clearTimeout(openTimer.current)
  }
  const openNow = () => {
    cancelOpen()
    cancelClose()
    setOpen(true)
  }

  const handleMouseEnter = () => {
    cancelClose()
    if (!open) {
      scheduleOpen()
    }
  }
  const handleMouseLeave = () => {
    cancelOpen()
    scheduleClose()
  }

  // 空动作集不渲染触发钮：调用方按权限过滤后可能一项不剩，此时整列
  // 也通常被省略，双保险避免出现无动作的空白按钮。
  if (actions.length === 0) {
    return null
  }

  return (
    <DropdownMenu open={open} onOpenChange={setOpen} modal={false}>
      <DropdownMenuTrigger asChild>
        <Button
          type="button"
          variant="ghost"
          size="icon-sm"
          aria-label={`操作 ${rowLabel}`}
          aria-expanded={open}
          aria-haspopup="menu"
          onMouseEnter={handleMouseEnter}
          onMouseLeave={handleMouseLeave}
          onClick={(event) => {
            // 悬停已打开时点击会被 Radix 的 toggle 收起：阻断默认切换，
            // 点击语义恒为「打开」。
            event.preventDefault()
            openNow()
          }}
        >
          <MoreHorizontalIcon aria-hidden className="size-4" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" onMouseEnter={cancelClose} onMouseLeave={handleMouseLeave}>
        {info !== undefined && info.length > 0 && (
          <>
            <div className="grid gap-0.5 px-2 py-1.5 text-sm">
              {info.map((item) => (
                <div key={item.label} className="flex items-center justify-between gap-4">
                  <span className="text-muted-foreground">{item.label}</span>
                  <span className="max-w-40 truncate font-medium" title={item.value === '' ? undefined : item.value}>
                    {item.value === '' ? '—' : item.value}
                  </span>
                </div>
              ))}
            </div>
            <DropdownMenuSeparator />
          </>
        )}
        {actions.map((action) => (
          <DropdownMenuItem
            key={action.label}
            variant={action.destructive === true ? 'destructive' : undefined}
            disabled={action.disabled === true}
            title={action.title}
            // 禁用原因拼入可访问名称：title 在多数读屏与键盘聚焦下不播报。
            aria-label={
              action.disabled === true && action.title !== undefined ? `${action.label}，原因：${action.title}` : undefined
            }
            onClick={() => {
              // 防御程序化点击：禁用项不执行动作也不收起菜单。
              if (action.disabled === true) {
                return
              }
              setOpen(false)
              action.onSelect()
            }}
          >
            {action.label}
          </DropdownMenuItem>
        ))}
      </DropdownMenuContent>
    </DropdownMenu>
  )
}
