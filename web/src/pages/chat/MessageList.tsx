import { useEffect, useRef, useState, type CSSProperties, type MouseEvent, type ReactNode } from 'react'
import { flushSync } from 'react-dom'
import { ChevronDownIcon, SparklesIcon } from 'lucide-react'
import {
  groupChatRuns,
  isTaskRunMessage,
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

// TaskRunNotice 是子 agent 任务结果回送（role=user 且 name=taskrun）的
// 提示块：居左的虚线弱化卡片，与用户提问气泡（品牌色、右对齐）明显区分，
// 只呈现回送的文本内容——按 React 文本节点渲染，不走 innerHTML。完整任
// 务卡片与任务列表归后续迭代。
function TaskRunNotice({ item }: { item: MessageItem }) {
  return (
    <article
      data-role={item.role}
      data-taskrun-notice="true"
      data-message-id={item.id}
      className="scroll-mt-6 flex flex-col items-start"
    >
      <span className="mb-1 px-1 text-xs text-muted-foreground">任务结果</span>
      <p className="max-w-[85%] rounded-2xl rounded-bl-sm border border-dashed bg-muted px-4 py-2.5 text-sm leading-relaxed wrap-break-word whitespace-pre-wrap text-muted-foreground">
        {item.content}
      </p>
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

// ProcessEntry 是聚合框的成员：思考项、工具调用项与中间正文（运行在正文
// 之后仍可能继续产生思考与工具调用，故除尾部最终回答外的助手正文都算过
// 程输出）。
type ProcessEntry = ReasoningItem | ToolCallItem | MessageItem

// isStepCounted 判断步骤是否计入摘要行：思考段与正文以可见内容为准（空段
// 且已收口不渲染空块，也不计入）；工具调用一律计入。
function isStepCounted(entry: ProcessEntry): boolean {
  if (entry.kind === 'reasoning' || entry.kind === 'message') {
    return entry.content !== '' || entry.streaming === true
  }
  return true
}

// runActiveOf 判断运行段内是否仍有成员处于流式/执行中：思考或正文增量中、
// 工具未收口即视为活跃。存活运行段（live）之外的兜底活跃信号。
function runActiveOf(entries: AssistantEntry[]): boolean {
  return entries.some(
    (entry) =>
      (entry.kind === 'tool' && !entry.done) ||
      (entry.kind === 'reasoning' && entry.streaming) ||
      (entry.kind === 'message' && entry.streaming === true),
  )
}

// nestedStickyStyle 给聚合框内部条目声明吸附让位量：内层思考卡/工具卡的
// 摘要栏吸附位下移一行摘要行的高度（py-1 + text-sm 行高 = 28px），与外层
// 摘要行（吸附在滚动区顶部）不重叠。
const nestedStickyStyle = { '--chat-nested-sticky-top': '1.75rem' } as CSSProperties

// tailLine 取文本的单行尾部（代码点截取，随增量不断推进）：换行折叠为空
// 格保证单行，超出宽度由摘要行的 truncate 兜底。
function tailLine(text: string): string {
  const chars = [...text.replace(/\s+/g, ' ')]
  const tail = chars.slice(-64).join('')
  return `${chars.length > 64 ? '…' : ''}${tail}`
}

// liveLineOf 取聚合框的单行推进摘要：自后向前找最近的活动成员——流式思
// 考取内容尾部（随增量不断推进），执行中工具取调用提示；无活动成员（步
// 骤间隙等）返回 undefined，由摘要行回落分类计数。流式中间正文不在此列：
// 正文流式期间它是尾部回答，由主轴正文气泡直接呈现。
function liveLineOf(items: ProcessEntry[]): string | undefined {
  for (let i = items.length - 1; i >= 0; i -= 1) {
    const item = items[i]
    if (item.kind === 'tool' && !item.done) {
      return item.name === '' ? '正在调用工具' : `正在调用 ${item.name}`
    }
    if (item.kind === 'reasoning' && item.streaming && item.content !== '') {
      return tailLine(item.content)
    }
  }
  return undefined
}

// ProcessTimeline 是中间步骤聚合框：一轮运行的全部思考与工具调用都收进
// 这里，主轴只留聚合框与正文。运行中默认不展开，摘要行以单行推进式显示
// 最新推送信息（流式思考尾部、执行中的工具调用，黄色脉冲状态点）；展开
// 后摘要行退回分类计数，运行终态停止脉冲。展开与收起完全由手动控制，无
// 自动开合；开合动画与思考卡一致（共享 CollapsibleContent 的高度过渡）。
// open 态覆盖共享组件的 overflow-hidden——它会把 position: sticky 的定位
// 基准劫持到动画容器上，内层卡片摘要栏便无法吸附到对话滚动区；闭合动画
// 期间保持裁切，收起不穿帮。摘要行吸附在消息滚动区顶部（内容超出视口时
// 保持可见，且随时可从吸附态收起）；内部条目复用思考卡、工具卡与主轴回
// 答气泡（AnswerEntry，中间正文与最终回答同款呈现），展开态与复制能力
// 不变。
function ProcessTimeline({ items, active }: { items: ProcessEntry[]; active: boolean }) {
  const [open, setOpen] = useState(false)
  const reasoningCount = items.filter((item) => item.kind === 'reasoning' && isStepCounted(item)).length
  const toolCount = items.filter((item) => item.kind === 'tool').length
  const messageCount = items.filter((item) => item.kind === 'message' && isStepCounted(item)).length
  const label = [
    reasoningCount > 0 ? `思考 ${reasoningCount} 次` : '',
    toolCount > 0 ? `工具 ${toolCount} 次` : '',
    messageCount > 0 ? `输出 ${messageCount} 段` : '',
  ]
    .filter(Boolean)
    .join(' · ')
  const line = active && !open ? liveLineOf(items) : undefined
  return (
    <Collapsible
      open={open}
      onOpenChange={setOpen}
      data-process-timeline={open ? 'open' : 'closed'}
      style={nestedStickyStyle}
      className="w-full"
    >
      <button
        type="button"
        aria-label={open ? '收起运行过程' : '展开运行过程'}
        aria-expanded={open}
        onClick={() => setOpen(!open)}
        className="sticky top-0 z-20 flex w-full cursor-pointer items-center gap-2 rounded-lg bg-background px-2 py-1 text-left text-sm text-muted-foreground transition-colors select-none hover:bg-soft"
      >
        <span
          aria-hidden
          className={`size-1.5 shrink-0 rounded-full ${active ? 'animate-pulse bg-warning-text' : 'bg-muted-foreground/70'}`}
        />
        <span className="min-w-0 flex-1 truncate">{line ?? label}</span>
        <ChevronDownIcon
          aria-hidden
          className={`size-4 shrink-0 opacity-60 transition-transform duration-200 ${open ? '[transform:rotate(180deg)]' : ''}`}
        />
      </button>
      <CollapsibleContent className="data-[state=open]:overflow-visible">
        <div className="mt-1 flex flex-col items-stretch gap-1.5 border-l pl-3">
          {items.map((entry) =>
            entry.kind === 'tool' ? (
              <ToolCallEntry key={entry.toolCallId} item={entry} />
            ) : entry.kind === 'message' ? (
              // 中间正文直接复用主轴回答气泡（AnswerEntry）：呈现与复制工
              // 具栏完全一致，只是位置换进聚合框，外部演化自动同步。
              <AnswerEntry key={entry.id} item={entry} />
            ) : (
              <ReasoningEntry key={entry.id} item={entry} />
            ),
          )}
        </div>
      </CollapsibleContent>
    </Collapsible>
  )
}

// AssistantRun 是一次助手运行的连续呈现：一条用户提问触发的全部助手侧
// 成员共用段首一个「助手」标签。一轮运行内消息按模式交替（思考 → 工具
// → 正文 × N → 最终回答）：只有尾部连续的助手正文是最终回答，留在主轴
// 成正文气泡；中间出现的正文只是过程输出（运行在其后仍可能继续产生思考
// 与工具调用），以回答气泡同款组件（AnswerEntry）原样收进聚合框——复用
// 而非复制实现，外部演化自动同步。正文与思考都经 Markdown 渲染，每个正
// 文气泡底部保留自己的复制工具栏。
// 聚合框全程收起、由用户手动展开；活跃度（存活运行段或段内仍有流式/执
// 行成员）只驱动摘要行的推进式单行与状态点脉冲。宽度收敛到气泡列（85%）。
function AssistantRun({ entries, live = false }: { entries: AssistantEntry[]; live?: boolean }) {
  const active = live || runActiveOf(entries)
  const process: ProcessEntry[] = []
  const answers: MessageItem[] = []
  let inAnswerTail = true
  for (let i = entries.length - 1; i >= 0; i -= 1) {
    const entry = entries[i]
    if (inAnswerTail && entry.kind === 'message') {
      answers.unshift(entry)
      continue
    }
    inAnswerTail = false
    process.unshift(entry)
  }
  return (
    <article data-role="assistant" className="flex flex-col items-start">
      <span className="mb-1 flex items-center gap-0.5 px-1 text-xs text-muted-foreground">
        {roleLabel('assistant')}
      </span>
      <div className="flex w-full max-w-[85%] flex-col items-start gap-1.5">
        {process.length > 0 && <ProcessTimeline items={process} active={active} />}
        {answers.map((item) => (
          <AnswerEntry key={item.id} item={item} />
        ))}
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

// ReasoningEntry 折叠展示一段模型思考内容：聚合框内的轻量灰字行——无卡
// 片壳（无边框/底色/阴影），摘要行在思考中显示载入态（旋转图标 +
// 「正在思考…」），结束后退化为「思考内容」，与主轴的实体回答气泡形成
// 「线 vs 块」的层级对比；正文默认收起，点按展开，Markdown 渲染并可复制
// 原文。复制按钮位于展开箭头左侧、默认透明，指针进入行（或键盘聚焦）后
// 才显现；空内容且已收口的段落不渲染空块。流式中的思考自动展开、收口后
// 自动折叠；内容限高滚动（超出部分内层滚动条），流式增量贴底跟随但尊重
// 用户回看——向上滚动即停止跟随，滚回底部附近恢复（与对话页滚动区同口
// 径）。摘要行吸附在滚动区顶部（嵌套于聚合框时经 CSS 变量让位），以页面
// 底色遮挡滚过的内容，长内容滚动中折叠入口保持可达。
function ReasoningEntry({ item }: { item: ReasoningItem }) {
  const streaming = item.streaming === true
  const [open, setOpen] = useState(streaming)
  const contentRef = useRef<HTMLDivElement | null>(null)
  // followRef 与对话页滚动区的贴底判定同口径：流式增量只在用户停在底部
  // 附近时跟随，向上回看即停止，滚回底部恢复；挂载时默认跟随到最新内容。
  const followRef = useRef(true)
  useEffect(() => {
    setOpen(streaming)
  }, [streaming])
  useEffect(() => {
    const el = contentRef.current
    if (streaming && el !== null && followRef.current) {
      el.scrollTop = el.scrollHeight
    }
  }, [item.content, streaming])
  if (!streaming && item.content === '') {
    return null
  }
  return (
    <Collapsible
      open={open}
      onOpenChange={setOpen}
      data-reasoning-state={streaming ? 'streaming' : 'done'}
      className="group/reasoning w-full"
    >
      <div className="sticky top-[var(--chat-nested-sticky-top,0px)] z-10 flex items-center gap-0.5 rounded-lg bg-background pr-0.5">
        <CollapsibleTrigger className="group flex min-w-0 flex-1 cursor-pointer items-center gap-2 rounded-lg px-2 py-1.5 text-left text-sm text-muted-foreground transition-colors select-none hover:bg-soft">
          {streaming ? (
            <Spinner aria-hidden className="size-3.5 shrink-0" />
          ) : (
            <SparklesIcon aria-hidden className="size-3.5 shrink-0" />
          )}
          {streaming ? '正在思考…' : '思考内容'}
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
            className={`size-4 opacity-60 transition-transform duration-200 ${open ? '[transform:rotate(180deg)]' : ''}`}
          />
        </button>
      </div>
      <CollapsibleContent>
        <div
          ref={contentRef}
          onScroll={(event) => {
            const el = event.currentTarget
            followRef.current = el.scrollHeight - el.scrollTop - el.clientHeight <= 24
          }}
          className="max-h-72 overflow-y-auto py-1 pl-6 pr-2 text-sm leading-relaxed text-muted-foreground"
        >
          <MarkdownContent text={item.content} streaming={streaming} />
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

// tryParseObject 尝试把文本解析为对象/数组：标量（字符串/数字/布尔/null）
// 与解析失败一律返回 undefined，由调用方回落纯文本，避免引号等冗余。
function tryParseObject(text: string): object | undefined {
  try {
    const value: unknown = JSON.parse(text)
    if (value !== null && typeof value === 'object') return value
    return undefined
  } catch {
    return undefined
  }
}

// parseJsonObject 把不可信的参数/结果文本解析为可树形呈现的对象/数组：
// 除整体即 JSON 的常见形态外，还容错两种包装——markdown 围栏（```json
// ... ```）与二次 JSON 编码的字符串（内层仍是对象/数组时取内层）。仅用于
// 展示解析，复制原文始终取未加工的原始文本。
function parseJsonObject(text: string): object | undefined {
  const direct = tryParseObject(text)
  if (direct !== undefined) return direct
  const fenced = text.trim().match(/^```[a-zA-Z0-9_-]*\s*([\s\S]*?)\s*```$/)
  if (fenced && tryParseObject(fenced[1]) !== undefined) {
    return tryParseObject(fenced[1])
  }
  try {
    const value: unknown = JSON.parse(text)
    if (typeof value === 'string') {
      return tryParseObject(value)
    }
  } catch {
    // 非二次编码形态，回落纯文本。
  }
  return undefined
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
      className="rounded-lg bg-code-surface p-3"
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

// ToolCallEntry 折叠展示一次工具调用：聚合框内的轻量灰字行——无卡片壳
// （无边框/底色/阴影），摘要行只含工具名（「调用 xx」），运行状态由前缀
// 状态点标识（绿色已收口 / 黄色脉冲执行中），与主轴的实体回答气泡形成层
// 级对比；参数与结果仅在展开后可见（缩进 + 浅底色块承载，JSON 树不变），
// 两段标题右侧各有复制图标（复制对应原文，JSON 树只改变呈现、不改复制
// 内容）。展开态下摘要行吸附在滚动区顶部（嵌套于聚合框时经 CSS 变量让
// 位，以页面底色遮挡滚过的内容），长内容滚动中折叠入口保持可达。
function ToolCallEntry({ item }: { item: ToolCallItem }) {
  const [open, setOpen] = useState(false)
  const settled = item.result !== null || item.done
  return (
    <Collapsible
      open={open}
      onOpenChange={setOpen}
      data-tool-state={item.result !== null ? 'result' : 'running'}
      className="w-full"
    >
      <CollapsibleTrigger className="group sticky top-[var(--chat-nested-sticky-top,0px)] z-10 flex w-full cursor-pointer items-center gap-2 rounded-lg bg-background px-2 py-1.5 text-left text-sm text-muted-foreground transition-colors select-none hover:bg-soft">
        <span
          aria-hidden
          className={`size-1.5 shrink-0 rounded-full ${settled ? 'bg-success-text' : 'animate-pulse bg-warning-text'}`}
        />
        {`调用 ${item.name || '(未知)'}`}
        <ChevronDownIcon
          aria-hidden
          className="ml-auto size-4 shrink-0 text-muted-foreground opacity-60 transition-transform duration-200 group-data-[state=open]:[transform:rotate(180deg)]"
        />
      </CollapsibleTrigger>
      <CollapsibleContent>
        <div className="space-y-2 py-1 pl-6 pr-2">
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

// MessageList 按到达顺序渲染对话项：用户/系统消息独立成组（role=user 且
// name=taskrun 的任务结果回送渲染为 TaskRunNotice 提示块，不走用户气泡）；
// 一次运行的全部助手侧成员（思考、工具调用、正文）合并为一个助手运行段，
// 共用段首「助手」标签。一轮运行内消息按模式交替：只有尾部连续的助手正
// 文是最终回答，中间正文与思考、工具调用一律收进聚合框，主轴只留聚合框
// 与最终回答；running 修饰最后一个助手运行段为存活段，聚合框运行中保持
// 收起、摘要行单行推进显示最新推送信息（见 AssistantRun）。运行中且无任
// 何流式项时补一行载入提示——模型在等首个 token 或内部处理阶段，界面仍
// 需表达「正在思考」。空列表给出占位文案。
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
  // 存活运行段：running 时的最后一个助手运行段。收敛只发生在运行终态，
  // 过程步骤的暂时收口（步骤间隙、正文仍在流式）不触发收敛。
  let lastLiveRun = -1
  if (running) {
    const runs = groupChatRuns(items)
    for (let i = runs.length - 1; i >= 0; i -= 1) {
      if (runs[i].kind === 'assistant') {
        lastLiveRun = i
        break
      }
    }
  }
  return (
    <div role="log" aria-label="对话消息" className="space-y-3">
      {items.length === 0 && !running && (
        <div className="rounded-xl border border-dashed px-4 py-8 text-center text-sm text-muted-foreground">
          <p>暂无消息，发送第一条消息开始对话。</p>
        </div>
      )}
      {groupChatRuns(items).map((run, index) => {
        if (run.kind === 'item') {
          if (isTaskRunMessage(run.item)) {
            return <TaskRunNotice key={run.item.id} item={run.item} />
          }
          return (
            <MessageTurn
              key={run.item.id}
              item={run.item}
              userTools={renderUserTools?.(run.item)}
              editor={editBubble !== undefined && editBubble.messageId === run.item.id ? editBubble.editor : undefined}
            />
          )
        }
        // running 只修饰最后一个助手运行段：存活段摘要行推进显示活动信息，
        // 历史段按终态静态呈现。
        return <AssistantRun key={assistantRunKey(run.entries[0])} entries={run.entries} live={index === lastLiveRun} />
      })}
      {running && !streaming && !toolRunning && (
        <div role="status" aria-live="polite" className="flex items-center gap-2 text-sm text-muted-foreground">
          <Spinner aria-hidden className="size-3.5 shrink-0" />
          正在思考…
        </div>
      )}
    </div>
  )
}
