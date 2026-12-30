import { useMemo } from 'react'
import { isQuestionMessage, type ChatItem } from '../../agui/events'
import {
  Popover,
  PopoverAnchor,
  PopoverContent,
} from '@/components/ui/popover'
import { ForkNavigator } from './ForkNavigator'
import { useHoverPopover } from './useHoverPopover'

// QuestionNode 是一条可跳转的提问：id 与用户消息同源，text 是消息正文。
// fork 是该提问在其分叉组内的位次（index 从 0 计）：树化会话才有，弹框
// 列表以此显示 i/n 位次。
export interface QuestionNode {
  id: string
  text: string
  fork?: { index: number; count: number }
}

// userQuestionsOf 按流内顺序提取用户提问节点：只取提问消息（isQuestionMessage
// 口径——任务结果回送虽为 user 角色，但不是提问、没有主线 Q 节点，计入会
// 使后续提问位次后移），空正文不造节点（历史脏数据不生成不可读的跳转目
// 标）。forkOf 由调用方按树投影提供分叉位次（存量无树会话不传，节点不带
// fork）。
export function userQuestionsOf(
  items: ChatItem[],
  forkOf?: (messageId: string) => { index: number; count: number } | undefined,
): QuestionNode[] {
  const questions: QuestionNode[] = []
  for (const item of items) {
    if (item.kind === 'message' && isQuestionMessage(item) && item.content !== '') {
      questions.push({ id: item.id, text: item.content, fork: forkOf?.(item.id) })
    }
  }
  return questions
}

// QuestionNavigator 是消息区右侧中部的提问导航：竖排圆点对应每条提问，
// 悬浮弹出单行提问列表（超长省略，行尾带分叉位次 i/n），点圆点或列表
// 项都滚动到对应提问。没有提问时不渲染。滚动位置由调用方按 id 定位，
// 本组件不感知滚动容器。
export function QuestionNavigator({
  items,
  onJump,
  forkOf,
  onForkSwitch,
  forkBusy = false,
}: {
  items: ChatItem[]
  onJump: (messageId: string) => void
  forkOf?: (messageId: string) => { index: number; count: number } | undefined
  // onForkSwitch 提供后，分叉提问的弹框行内出现 ‹ i/n › 切换控件（复用
  // ForkNavigator），可直接在导航里切换主线分支；切换不关闭弹框，行内
  // 位次随重投影即时更新。forkBusy 置真时切换控件禁用。
  onForkSwitch?: (messageId: string, direction: 'left' | 'right') => void
  forkBusy?: boolean
}) {
  const questions = useMemo(() => userQuestionsOf(items, forkOf), [items, forkOf])
  const { open, setOpen, cancelClose, scheduleClose, handleTriggerFocus, handleContentAutoFocus } = useHoverPopover()

  const jump = (messageId: string) => {
    onJump(messageId)
    cancelClose()
    setOpen(false)
  }

  if (questions.length === 0) {
    return null
  }

  return (
    // 外层不接收指针事件，只有圆点轨道可交互，避免遮挡消息区的滚动与点选。
    // 右侧留出滚动条宽度（8px slim）另加空隙，不压住滚动条。
    <div className="pointer-events-none absolute inset-y-0 right-4 flex items-center">
      <Popover open={open} onOpenChange={setOpen}>
        <PopoverAnchor asChild>
          <div
            role="group"
            aria-label="提问导航"
            onMouseEnter={() => {
              cancelClose()
              setOpen(true)
            }}
            onMouseLeave={scheduleClose}
            className="pointer-events-auto flex max-h-[60%] flex-col items-center gap-1.5 overflow-y-auto rounded-full border border-transparent bg-soft px-1 py-2 transition-colors duration-200 hover:border-border hover:bg-card hover:shadow-sm"
          >
            {questions.map((question, index) => (
              <button
                key={question.id}
                type="button"
                aria-label={`跳转到提问 ${index + 1}`}
                onClick={() => jump(question.id)}
                onFocus={handleTriggerFocus}
                // 24px 触控目标下限（WCAG 2.5.8），视觉点保持小尺寸。
                className="group flex size-6 shrink-0 cursor-pointer items-center justify-center rounded-full"
              >
                <span
                  aria-hidden
                  className="size-1.5 rounded-full bg-muted-foreground transition-colors group-hover:bg-primary"
                />
              </button>
            ))}
          </div>
        </PopoverAnchor>
        <PopoverContent
          side="left"
          align="center"
          sideOffset={8}
          aria-label="提问列表"
          className="w-72 p-1.5"
          onMouseEnter={cancelClose}
          onMouseLeave={scheduleClose}
          onOpenAutoFocus={handleContentAutoFocus}
        >
          <ul className="space-y-0.5">
            {questions.map((question) => {
              const switchable = question.fork !== undefined && onForkSwitch !== undefined
              return (
                <li key={question.id}>
                  <div className="flex w-full items-center gap-1.5 rounded-md px-1.5 py-1 transition-colors hover:bg-brand-soft">
                    <button
                      type="button"
                      title={question.text}
                      onClick={() => jump(question.id)}
                      className="min-w-0 flex-1 cursor-pointer truncate text-left text-sm text-foreground select-none"
                    >
                      {question.text}
                    </button>
                    {/* 位次徽标常显（fork 存在即展示）；切换控件仅在提供
                        onForkSwitch 时出现（复用 ForkNavigator，含位次
                        展示）。aria-hidden 保持行可访问名称为提问原文。 */}
                    {question.fork !== undefined && !switchable && (
                      <span aria-hidden className="shrink-0 text-xs tabular-nums text-muted-foreground">
                        {question.fork.index + 1}/{question.fork.count}
                      </span>
                    )}
                    {switchable && question.fork !== undefined && (
                      <ForkNavigator
                        index={question.fork.index}
                        count={question.fork.count}
                        disabled={forkBusy}
                        onPrev={() => onForkSwitch(question.id, 'left')}
                        onNext={() => onForkSwitch(question.id, 'right')}
                      />
                    )}
                  </div>
                </li>
              )
            })}
          </ul>
        </PopoverContent>
      </Popover>
    </div>
  )
}
