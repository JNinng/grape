import { useRef, useState, type MouseEvent, type ReactNode } from 'react'
import { flushSync } from 'react-dom'
import { ChevronDownIcon, SparklesIcon } from 'lucide-react'
import {
  groupChatRuns,
  type AssistantEntry,
  type ChatItem,
  type MessageItem,
  type ReasoningItem,
  type ToolCallItem,
} from '../../agui/events'
import {
  Collapsible,
  CollapsibleContent,
  CollapsibleTrigger,
} from '@/components/ui/collapsible'
import { Spinner } from '@/components/ui/spinner'
import { CopyTextButton } from '@/components/copy-text-button'
import { MarkdownContent, renderedPlainTextOf } from '@/components/markdown'
import { JsonView, collapseAllNested } from 'react-json-view-lite'
import { AnswerCopyMenu } from './AnswerCopyMenu'

// sanitize 口径：模型文本与工具参数/结果一律不可信。assistant 正文与思考
// 内容经 components/markdown 的 Streamdown 管线渲染（不解析原始 HTML，
// sanitize + 链接/图片加固，外链图片不渲染）；用户消息以 React 文本节点
// 渲染（等价于 textContent）。工具参数/结果优先以 JSON 树呈现（见
// JsonOrText）：解析为对象/数组时走 JsonView，解析失败或标量值回落为纯
// 文本节点，二者均不走 HTML 注入路径。
function roleLabel(role: MessageItem['role']): string {
  switch (role) {
    case 'user':
      return '你'
    case 'assistant':
      return '助手'
    default:
      return '系统'
  }
}

// MessageBubble 是文本气泡本体（不含角色标签与对齐外壳）：用户消息为
// 品牌紫气泡，系统消息为卡片气泡；只有用户/系统消息走这里（原文直显，
// 不做 Markdown 解析）。流式输出中在文末追加闪烁竖线，表示仍在增量。
function MessageBubble({ item }: { item: MessageItem }) {
  const isUser = item.role === 'user'
  return (
    <p
      data-streaming={item.streaming ? 'true' : undefined}
      className={`max-w-[85%] rounded-2xl px-4 py-2.5 text-sm leading-relaxed wrap-break-word whitespace-pre-wrap ${
        isUser
          ? 'rounded-br-sm bg-primary text-primary-foreground shadow-xs'
          : 'rounded-bl-sm border bg-card text-card-foreground shadow-xs'
      }`}
    >
      {item.content}
      {item.streaming && (
        <span aria-hidden className="ml-0.5 inline-block h-4 w-1 animate-pulse rounded-sm bg-current align-text-bottom" />
      )}
    </p>
  )
}

// MessageTurn 是带角色标签的单项消息（用户 / 系统）：标签在气泡上方，
// 用户消息右对齐。data-message-id 供提问导航按 id 定位滚动；scroll-mt-6
// 让 scrollIntoView 停在气泡上沿时留出呼吸空间。用户提问下方右侧有
// 「复制提问」图标与调用方注入的附加工具（重编辑 / 分支切换，树化会话
// 才有），默认透明，指针进入该条消息或键盘聚焦后显示。editor 非空即该
// 条处于行内编辑态：气泡与工具行整体替换为编辑器。
function MessageTurn({
  item,
  userTools,
  editor,
}: {
  item: MessageItem
  userTools?: ReactNode
  editor?: ReactNode
}) {
  const isUser = item.role === 'user'
  const editing = editor !== undefined && isUser
  return (
    <article
      data-role={item.role}
      data-message-id={item.id}
      className={`scroll-mt-6 ${isUser ? 'group/user flex flex-col items-end' : 'flex flex-col items-start'}`}
    >
      <span className="mb-1 px-1 text-xs text-muted-foreground">{roleLabel(item.role)}</span>
      {editing ? (
        editor
      ) : (
        <MessageBubble item={item} />
      )}
      {isUser && !editing && (item.content !== '' || userTools !== undefined) && (
        <div className="hover-reveal pointer-events-none mt-1 flex items-center gap-1.5 px-1 opacity-0 transition-opacity focus-within:pointer-events-auto focus-within:opacity-100 group-hover/user:pointer-events-auto group-hover/user:opacity-100">
          {userTools}
          {item.content !== '' && <CopyTextButton text={item.content} label="复制提问" />}
        </div>
      )}
    </article>
  )
}

// assistantRunKey 取运行段渲染键：工具成员用调用 ID，其余用消息 ID；分组
// 保证段内至少一个成员，undefined 兜底只为类型完整。
function assistantRunKey(entry: AssistantEntry | undefined): string {
  if (entry === undefined) {
    return 'assistant-run'
  }
  return entry.kind === 'tool' ? entry.toolCallId : entry.id
}

// AssistantRun 是一次助手运行的连续呈现：一条用户提问触发的多轮「思考 →
// 工具调用 → 正文」共用段首一个「助手」标签，成员按流内时序连续排布，
// 不逐轮重复角色标签；宽度收敛到气泡列（85%）。正文与思考都经 Markdown
// 渲染；每个正文气泡底部保留自己的复制工具栏。
function AssistantRun({ entries }: { entries: AssistantEntry[] }) {
  return (
    <article data-role="assistant" className="flex flex-col items-start">
      <span className="mb-1 flex items-center gap-0.5 px-1 text-xs text-muted-foreground">
        {roleLabel('assistant')}
      </span>
      <div className="flex w-full max-w-[85%] flex-col items-start gap-1.5">
        {entries.map((entry) => {
          if (entry.kind === 'reasoning') {
            return <ReasoningEntry key={entry.id} item={entry} />
          }
          if (entry.kind === 'tool') {
            return <ToolCallEntry key={entry.toolCallId} item={entry} />
          }
          return <AnswerEntry key={entry.id} item={entry} />
        })}
      </div>
    </article>
  )
}

// AnswerEntry 是助手正文气泡（运行段内可有多个：多段回复按流内时序各成
// 一泡）：底部左侧是复制工具栏——「复制全文」取渲染后的整体文本
// （innerText 口径，隐藏控件不计入），「复制原文」复制 Markdown 源文本。
// 空内容流式阶段保留闪烁光标占位。
function AnswerEntry({ item }: { item: MessageItem }) {
  const answerRef = useRef<HTMLDivElement | null>(null)
  return (
    <>
      <div
        ref={answerRef}
        data-streaming={item.streaming ? 'true' : undefined}
        className="w-full rounded-2xl rounded-bl-sm border bg-card px-4 py-2.5 text-sm leading-relaxed text-card-foreground shadow-xs"
      >
        {item.content === '' && item.streaming ? (
          <span aria-hidden className="inline-block h-4 w-1 animate-pulse rounded-sm bg-current align-text-bottom" />
        ) : (
          <MarkdownContent text={item.content} streaming={item.streaming ?? false} />
        )}
      </div>
      {item.content !== '' && (
        <div className="flex items-center gap-1 px-1">
          <AnswerCopyMenu
            whole={() => renderedPlainTextOf(answerRef.current)}
            source={() => item.content}
          />
        </div>
      )}
    </>
  )
}

// ReasoningEntry 折叠展示一段模型思考内容：摘要行在思考中显示载入态
// （旋转图标 +「正在思考…」），结束后退化为「思考内容」；正文默认收起，
// 点按展开，Markdown 渲染并可复制原文。复制按钮位于展开箭头左侧、默认
// 透明，指针进入思考框（或键盘聚焦）后才显现；空内容且已收口的段落不
// 渲染空块。
function ReasoningEntry({ item }: { item: ReasoningItem }) {
  const [open, setOpen] = useState(false)
  if (!item.streaming && item.content === '') {
    return null
  }
  return (
    <Collapsible
      open={open}
      onOpenChange={setOpen}
      data-reasoning-state={item.streaming ? 'streaming' : 'done'}
      className="group/reasoning w-full overflow-hidden rounded-xl border border-dashed bg-card shadow-xs"
    >
      <div className="flex items-center gap-0.5 pr-1.5">
        <CollapsibleTrigger className="group flex min-w-0 flex-1 cursor-pointer items-center gap-2 px-3 py-1.5 text-left text-sm text-muted-foreground transition-colors select-none hover:bg-soft">
          {item.streaming ? (
            <Spinner aria-hidden className="size-3.5 shrink-0" />
          ) : (
            <SparklesIcon aria-hidden className="size-3.5 shrink-0" />
          )}
          {item.streaming ? '正在思考…' : '思考内容'}
        </CollapsibleTrigger>
        {item.content !== '' && (
          <span className="hover-reveal pointer-events-none opacity-0 transition-opacity focus-within:pointer-events-auto focus-within:opacity-100 group-hover/reasoning:pointer-events-auto group-hover/reasoning:opacity-100">
            <CopyTextButton text={item.content} />
          </span>
        )}
        <button
          type="button"
          aria-label={open ? '收起思考内容' : '展开思考内容'}
          aria-expanded={open}
          onClick={() => setOpen(!open)}
          className="flex size-7 shrink-0 cursor-pointer items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-soft hover:text-foreground"
        >
          <ChevronDownIcon
            aria-hidden
            className={`size-4 transition-transform duration-200 ${open ? '[transform:rotate(180deg)]' : ''}`}
          />
        </button>
      </div>
      <CollapsibleContent>
        <div className="border-t px-3.5 py-3 text-sm leading-relaxed text-muted-foreground">
          <MarkdownContent text={item.content} streaming={item.streaming} />
        </div>
      </CollapsibleContent>
    </Collapsible>
  )
}

// 工具参数/结果的 JSON 树样式：react-json-view-lite v2 的 style 接收的是
// 类名字符串（非 CSS 变量、无 dark/theme prop），故这里自给一套类名，颜色
// 全部落在 index.css 的 .jv-* 上（走语义 token，随浅/深主题与主题色系自动
// 联动）。不引入库自带 index.css（其默认 teal 暗色会破坏卡片配色）。
const jvStyle = {
  container: 'jv-container',
  basicChildStyle: 'jv-child',
  label: 'jv-label',
  clickableLabel: 'jv-label jv-clickable',
  nullValue: 'jv-null',
  undefinedValue: 'jv-undefined',
  numberValue: 'jv-number',
  stringValue: 'jv-string',
  booleanValue: 'jv-boolean',
  otherValue: 'jv-other',
  punctuation: 'jv-punct',
  expandIcon: 'jv-expand',
  collapseIcon: 'jv-collapse',
  collapsedContent: 'jv-collapsed',
  childFieldsContainer: 'jv-children',
  ariaLables: { collapseJson: '收起 JSON', expandJson: '展开 JSON' },
  stringifyStringValues: false,
  quotesForFieldNames: true,
  noQuotesForStringValues: false,
}

// parseJsonObject 尝试把不可信文本解析为对象/数组：仅对象/数组值得以树形
// 呈现（工具载荷的常见形态）；标量（字符串/数字/布尔/null）与解析失败一律
// 返回 undefined，由调用方回落纯文本，避免引号等冗余。
function parseJsonObject(text: string): object | undefined {
  try {
    const value: unknown = JSON.parse(text)
    if (value !== null && typeof value === 'object') return value
    return undefined
  } catch {
    return undefined
  }
}

// cascadeExpandIn 级联展开 scope 内的全部节点：父节点展开后子节点才进入 DOM，
// 故每展开一个就 flushSync 让 React 落盘，再继续展开下一层，直到无收起节点。
function cascadeExpandIn(scope: HTMLElement) {
  let guard = 0
  while (guard++ < 2000) {
    const btn = scope.querySelector<HTMLElement>('[role="button"][aria-expanded="false"]')
    if (!btn) break
    flushSync(() => {
      btn.click()
    })
  }
}

// JsonOrText 是工具参数/结果的统一呈现：解析为对象/数组时走可折叠 JSON 树，
// 否则回落为 .code-block 纯文本（React 文本节点，不解析原始 HTML）。
function JsonOrText({ text }: { text: string }) {
  const data = parseJsonObject(text)
  const containerRef = useRef<HTMLDivElement>(null)
  if (data === undefined) {
    return <pre className="code-block">{text}</pre>
  }
  // Ctrl/Cmd + 左键级联展开/收缩：点中节点则级联切换其整棵子树，点空白则
  // 对整棵 JSON 级联切换；叶子节点无可展开/收起则忽略。库的父子节点一旦
  // 收起即从 DOM 卸载（天然级联），展开需逐层 flushSync 落盘。捕获阶段拦
  // 截并 stopPropagation，阻止库默认「单击切换」把目标节点再次切回原态。
  const handleCtrlToggle = (event: MouseEvent) => {
    if (!(event.ctrlKey || event.metaKey)) return
    const root = containerRef.current
    if (!root) return
    event.preventDefault()
    event.stopPropagation()
    const origin = (event.target as HTMLElement).closest<HTMLElement>('[role="treeitem"]')
    const expandedAttr = origin?.getAttribute('aria-expanded')
    if (origin === null) {
      if (root.querySelector('[role="button"][aria-expanded="true"]')) {
        root.querySelectorAll<HTMLElement>('[role="button"][aria-expanded="true"]').forEach((b) => b.click())
      } else {
        cascadeExpandIn(root)
      }
    } else if (expandedAttr === null) {
      return
    } else if (expandedAttr === 'true') {
      origin.querySelectorAll<HTMLElement>('[role="button"][aria-expanded="true"]').forEach((b) => b.click())
    } else {
      cascadeExpandIn(origin)
    }
  }
  return (
    <div
      ref={containerRef}
      onClickCapture={handleCtrlToggle}
      title="Ctrl/⌘ + 点击 级联展开/收缩"
      className="rounded-lg bg-muted p-3"
    >
      <JsonView
        data={data}
        style={jvStyle}
        shouldExpandNode={collapseAllNested}
        clickToExpandNode
      />
    </div>
  )
}

// ToolCallEntry 折叠展示一次工具调用：摘要行含工具名与状态；参数与
// 结果仅在展开后可见，两段标题右侧各有复制图标（复制对应原文）。摘要行
// 的文案保持单一直接文本节点（工具名与状态一体呈现），状态点与展开箭头
// 为无障碍隐藏的装饰。
function ToolCallEntry({ item }: { item: ToolCallItem }) {
  const [open, setOpen] = useState(false)
  const state = item.result !== null ? '结果' : item.done ? '已结束' : '运行中'
  const settled = item.result !== null || item.done
  return (
    <Collapsible
      open={open}
      onOpenChange={setOpen}
      data-tool-state={item.result !== null ? 'result' : 'running'}
      className="w-full overflow-hidden rounded-xl border bg-card shadow-sm"
    >
      <CollapsibleTrigger className="group flex w-full cursor-pointer items-center gap-2 px-3 py-1.5 text-left text-sm text-muted-foreground transition-colors select-none hover:bg-soft">
        <span
          aria-hidden
          className={`size-1.5 shrink-0 rounded-full ${settled ? 'bg-success-text' : 'animate-pulse bg-warning-text'}`}
        />
        {`工具 ${item.name || '(未知)'} · ${state}`}
        <ChevronDownIcon
          aria-hidden
          className="ml-auto size-4 shrink-0 text-muted-foreground transition-transform duration-200 group-data-[state=open]:[transform:rotate(180deg)]"
        />
      </CollapsibleTrigger>
      <CollapsibleContent>
        <div className="space-y-2 border-t px-3.5 py-3">
          {item.argsText !== '' && (
            <>
              <div className="flex items-center justify-between gap-2">
                <h4 className="text-xs font-medium text-muted-foreground">参数</h4>
                <CopyTextButton text={item.argsText} label="复制参数" />
              </div>
              <JsonOrText text={item.argsText} />
            </>
          )}
          {item.result !== null && (
            <>
              <div className="flex items-center justify-between gap-2">
                <h4 className="text-xs font-medium text-muted-foreground">结果</h4>
                <CopyTextButton text={item.result} label="复制结果" />
              </div>
              <JsonOrText text={item.result} />
            </>
          )}
        </div>
      </CollapsibleContent>
    </Collapsible>
  )
}

// MessageList 按到达顺序渲染对话项：用户/系统消息独立成组；一次运行的
// 全部助手侧成员（思考框、工具卡、正文）合并为一个助手运行段，共用段首
// 「助手」标签并按流内时序连续排布。运行中且无任何流式项时补一行载入提
// 示——模型在等首个 token 或内部处理阶段，界面仍需表达「正在思考」；工
// 具执行中由工具卡自身的运行态承担提示，不重复呈现。空列表给出占位文案。
export function MessageList({
  items,
  running = false,
  renderUserTools,
  editBubble,
}: {
  items: ChatItem[]
  running?: boolean
  // renderUserTools 为用户消息注入附加工具（重编辑按钮、分支切换控件）：
  // 树化会话由调用方按树投影生成，其余情况不传（工具位只有复制按钮）。
  renderUserTools?: (item: MessageItem) => ReactNode
  // editBubble 声明当前处于行内编辑态的用户消息：该条气泡与工具行整体
  // 替换为调用方提供的编辑器节点（同一时刻至多一条）。
  editBubble?: { messageId: string; editor: ReactNode }
}) {
  const streaming = items.some(
    (item) => (item.kind === 'message' && item.streaming) || (item.kind === 'reasoning' && item.streaming),
  )
  const toolRunning = items.some((item) => item.kind === 'tool' && !item.done)
  return (
    <div role="log" aria-label="对话消息" className="space-y-3">
      {items.length === 0 && !running && (
        <div className="rounded-xl border border-dashed px-4 py-8 text-center text-sm text-muted-foreground">
          <p>暂无消息，发送第一条消息开始对话。</p>
        </div>
      )}
      {groupChatRuns(items).map((run) =>
        run.kind === 'item' ? (
          <MessageTurn
            key={run.item.id}
            item={run.item}
            userTools={renderUserTools?.(run.item)}
            editor={editBubble !== undefined && editBubble.messageId === run.item.id ? editBubble.editor : undefined}
          />
        ) : (
          <AssistantRun key={assistantRunKey(run.entries[0])} entries={run.entries} />
        ),
      )}
      {running && !streaming && !toolRunning && (
        <div role="status" aria-live="polite" className="flex items-center gap-2 text-sm text-muted-foreground">
          <Spinner aria-hidden className="size-3.5 shrink-0" />
          正在思考…
        </div>
      )}
    </div>
  )
}
