import { useEffect, useRef, useState, type FocusEvent } from 'react'

// 关闭延迟：指针在触发器与浮层内容之间移动时留出缓冲，避免闪烁。
const CLOSE_DELAY_MS = 120

// useHoverPopover 是「悬浮展开、移出延迟收起」的受控浮层状态：触发器与
// 浮层内容共用同一组事件（进入取消关闭、移出延迟关闭），指针从触发器
// 移入浮层时不会闪断。选择与点击关闭由调用方通过 setOpen 完成。
//
// 键盘通道：触发器获得 :focus-visible 焦点（Tab/回车聚焦，鼠标点击不算）
// 时同样打开，并标记本次为键盘打开——浮层内容据此放行 onOpenAutoFocus，
// 让焦点进入内容（内容经 portal 渲染在 body 末尾，不自动聚焦则键盘用户
// 永远 Tab 不到）。指针路径维持不抢焦点的 hover 体验。
export function useHoverPopover() {
  const [open, setOpenState] = useState(false)
  const [keyboardOpen, setKeyboardOpen] = useState(false)
  const closeTimer = useRef<number | null>(null)

  const cancelClose = () => {
    if (closeTimer.current !== null) {
      window.clearTimeout(closeTimer.current)
      closeTimer.current = null
    }
  }

  const scheduleClose = () => {
    cancelClose()
    closeTimer.current = window.setTimeout(() => setOpenState(false), CLOSE_DELAY_MS)
  }

  // setOpen 统一收口：关闭时一并复位键盘标记。
  const setOpen = (open: boolean) => {
    if (!open) {
      setKeyboardOpen(false)
    }
    setOpenState(open)
  }

  // 触发器的 onFocus 处理：仅键盘聚焦时打开（鼠标点击聚焦不触发，
  // 避免与 hover 路径重复）。
  const handleTriggerFocus = (event: FocusEvent<HTMLElement>) => {
    if (event.currentTarget.matches(':focus-visible')) {
      cancelClose()
      setKeyboardOpen(true)
      setOpenState(true)
    }
  }

  // 浮层内容的 onOpenAutoFocus 策略：键盘打开时放行聚焦，指针打开时
  // 保持不抢焦点。
  const handleContentAutoFocus = (event: Event) => {
    if (!keyboardOpen) {
      event.preventDefault()
    }
  }

  useEffect(() => {
    return () => {
      if (closeTimer.current !== null) {
        window.clearTimeout(closeTimer.current)
      }
    }
  }, [])

  return { open, setOpen, cancelClose, scheduleClose, handleTriggerFocus, handleContentAutoFocus }
}
