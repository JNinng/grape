import { useEffect, useRef, useState } from 'react'
import { BlocksIcon, RotateCcwIcon } from 'lucide-react'
import { Popover, PopoverAnchor, PopoverContent } from '@/components/ui/popover'
import { Switch } from '@/components/ui/switch'
import { fetchToolboxes, resetToolbox, setToolboxEnabled, type ToolboxState } from '../../api/sessionTools'
import { loadToolboxOverrides, saveToolboxOverride } from '../../agui/toolboxPrefs'
import { useHoverPopover } from './useHoverPopover'

// ToolboxPanel 是输入框左侧的「会话工具」控件（图标触发器，悬浮弹出）：
// 列出工具箱与「本会话覆盖 / 用户默认」两级开关，生效值按「本会话覆盖 >
// 用户默认 > 缺省启用」解析展示。本会话覆盖存浏览器本地经 forwardedProps
// 随运行下发，用户默认经 {base}/toolboxes 写后端（契约见 agui/toolboxPrefs.ts
// 与 api/sessionTools.ts）。乐观更新失败回滚并提示；运行中禁用（启停对
// 在途运行不即时生效，与思考强度控件同一口径）。
export function ToolboxPanel({ threadId, disabled = false }: { threadId: string; disabled?: boolean }) {
  const { open, setOpen, cancelClose, scheduleClose, handleTriggerFocus, handleContentAutoFocus } = useHoverPopover()
  // userToolboxes 是后端用户级状态投影；overrides 是当前会话的本地覆盖
  // （挂载即读，换会话时重读——上一会话的会话级覆盖不残留到新会话）。
  const [userToolboxes, setUserToolboxes] = useState<ToolboxState[]>([])
  const [overrides, setOverrides] = useState<Record<string, boolean>>(() => loadToolboxOverrides(threadId))
  const [error, setError] = useState<string | null>(null)
  // loaded 区分「尚未返回」与「确认为空」：打开即拉取，返回前不渲染空态。
  const [loaded, setLoaded] = useState(false)
  const prevThreadRef = useRef(threadId)
  if (prevThreadRef.current !== threadId) {
    prevThreadRef.current = threadId
    setOverrides(loadToolboxOverrides(threadId))
  }

  // 打开面板时拉取用户级状态：面板内自持，不占用页面级状态。
  useEffect(() => {
    if (!open) {
      return
    }
    let cancelled = false
    setError(null)
    setLoaded(false)
    fetchToolboxes()
      .then((list) => {
        if (!cancelled) {
          setUserToolboxes(list)
          setLoaded(true)
        }
      })
      .catch((err: unknown) => {
        if (!cancelled) {
          setError(err instanceof Error ? err.message : '工具箱加载失败')
          setLoaded(true)
        }
      })
    return () => {
      cancelled = true
    }
  }, [open])

  const patchToolbox = (name: string, patch: Partial<ToolboxState>) => {
    setUserToolboxes((list) => list.map((box) => (box.name === name ? { ...box, ...patch } : box)))
  }

  // effectiveOf 按展示优先级推导生效值：本地覆盖 > 用户默认 > 缺省启用。
  const effectiveOf = (box: ToolboxState): boolean => {
    const override = overrides[box.name]
    if (override !== undefined) {
      return override
    }
    return box.userEnabled ?? true
  }

  const reportFailure = (name: string, err: unknown) => {
    // 乐观更新失败回滚到后端用户级值，错误文案面板内提示（不打断对话）。
    void fetchToolboxes()
      .then((list) => {
        const fresh = list.find((b) => b.name === name)
        if (fresh !== undefined) {
          patchToolbox(name, fresh)
        }
      })
      .catch(() => undefined)
    setError(err instanceof Error ? err.message : '保存失败')
  }

  // changeUserDefault 写用户级默认：先本地乐观更新，再请求后端。
  const changeUserDefault = async (box: ToolboxState, enabled: boolean) => {
    patchToolbox(box.name, { userEnabled: enabled })
    try {
      await setToolboxEnabled({ toolbox: box.name, enabled })
    } catch (err) {
      reportFailure(box.name, err)
    }
  }

  // clearUserDefault 清用户级默认（回落缺省启用）。
  const clearUserDefault = async (box: ToolboxState) => {
    patchToolbox(box.name, { userEnabled: null })
    try {
      await resetToolbox({ toolbox: box.name })
    } catch (err) {
      reportFailure(box.name, err)
    }
  }

  // changeSessionOverride 写本地会话覆盖：同步 localStorage 与面板状态，
  // 下一次运行的 forwardedProps 即携带新值。
  const changeSessionOverride = (box: ToolboxState, enabled: boolean) => {
    saveToolboxOverride(threadId, box.name, enabled)
    setOverrides((prev) => ({ ...prev, [box.name]: enabled }))
  }

  // clearSessionOverride 清本地会话覆盖（回落用户默认/缺省）。
  const clearSessionOverride = (box: ToolboxState) => {
    saveToolboxOverride(threadId, box.name, null)
    setOverrides((prev) => {
      const next = { ...prev }
      delete next[box.name]
      return next
    })
  }

  return (
    <Popover open={open} onOpenChange={setOpen}>
      {/* 与 ThinkingPicker 同款 Anchor 交互：悬浮与点击都只负责「打开」。 */}
      <PopoverAnchor asChild>
        <button
          type="button"
          disabled={disabled}
          aria-haspopup="dialog"
          aria-expanded={open}
          aria-label="会话工具"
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
          title="会话工具（启停对后续发送的消息生效）"
          className="flex size-9 shrink-0 cursor-pointer items-center justify-center rounded-lg text-muted-foreground transition-colors select-none hover:bg-soft disabled:cursor-not-allowed disabled:opacity-50"
        >
          <BlocksIcon aria-hidden className="size-4 shrink-0" />
        </button>
      </PopoverAnchor>
      <PopoverContent
        side="top"
        align="start"
        sideOffset={6}
        aria-label="会话工具"
        className="w-80 p-3"
        onMouseEnter={cancelClose}
        onMouseLeave={scheduleClose}
        onOpenAutoFocus={handleContentAutoFocus}
      >
        <p className="pb-1 text-xs text-muted-foreground">
          会话工具：用户默认作用于全部新会话，本会话覆盖优先于用户默认；停用后模型不可见也不可调用。
        </p>
        {error !== null && (
          <p role="alert" className="pb-1 text-xs text-destructive">
            {error}
          </p>
        )}
        {!loaded && error === null && (
          <p role="status" className="py-2 text-center text-xs text-muted-foreground">
            加载中…
          </p>
        )}
        <ul className="space-y-2">
          {userToolboxes.map((box) => (
            <li key={box.name} className="rounded-lg border border-border p-2">
              <div className="flex items-center justify-between gap-2">
                <div className="min-w-0">
                  <p className="truncate text-sm font-medium text-foreground">{box.name}</p>
                  <p className="truncate text-xs text-muted-foreground">{box.description}</p>
                </div>
                <span
                  className={`shrink-0 rounded-full px-2 py-0.5 text-xs ${
                    effectiveOf(box) ? 'bg-success-soft text-success-text' : 'bg-muted text-muted-foreground'
                  }`}
                >
                  生效：{effectiveOf(box) ? '启用' : '停用'}
                </span>
              </div>
              <div className="mt-2 space-y-1.5">
                <div className="flex items-center justify-between gap-2">
                  <span className="text-xs text-muted-foreground">本会话覆盖</span>
                  <div className="flex items-center gap-1.5">
                    {overrides[box.name] !== undefined && (
                      <button
                        type="button"
                        aria-label={`清除 ${box.name} 的会话覆盖`}
                        title="清除后回落用户默认/缺省"
                        onClick={() => clearSessionOverride(box)}
                        className="flex cursor-pointer items-center gap-1 rounded-md px-1.5 py-1 text-xs text-muted-foreground transition-colors hover:bg-soft hover:text-foreground"
                      >
                        <RotateCcwIcon aria-hidden className="size-3" />
                        清除
                      </button>
                    )}
                    <Switch
                      aria-label={`${box.name} 本会话覆盖`}
                      checked={overrides[box.name] ?? effectiveOf(box)}
                      onCheckedChange={(checked) => changeSessionOverride(box, checked)}
                    />
                  </div>
                </div>
                <div className="flex items-center justify-between gap-2">
                  <span className="text-xs text-muted-foreground">用户默认</span>
                  <div className="flex items-center gap-1.5">
                    {box.userEnabled !== null && (
                      <button
                        type="button"
                        aria-label={`清除 ${box.name} 的用户默认`}
                        title="清除后回落缺省（启用）"
                        onClick={() => void clearUserDefault(box)}
                        className="flex cursor-pointer items-center gap-1 rounded-md px-1.5 py-1 text-xs text-muted-foreground transition-colors hover:bg-soft hover:text-foreground"
                      >
                        <RotateCcwIcon aria-hidden className="size-3" />
                        清除
                      </button>
                    )}
                    <Switch
                      aria-label={`${box.name} 用户默认`}
                      checked={box.userEnabled ?? true}
                      onCheckedChange={(checked) => void changeUserDefault(box, checked)}
                    />
                  </div>
                </div>
              </div>
            </li>
          ))}
          {loaded && userToolboxes.length === 0 && error === null && (
            <li className="py-2 text-center text-xs text-muted-foreground">暂无可用工具箱</li>
          )}
        </ul>
      </PopoverContent>
    </Popover>
  )
}
