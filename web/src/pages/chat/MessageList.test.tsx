import { cleanup, fireEvent, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ChatItem } from '../../agui/events'
import { MessageList } from './MessageList'

afterEach(cleanup)

// stubClipboard 安装可断言的剪贴板替身；用例结束调用 restoreClipboard。
function stubClipboard() {
  const writeText = vi.fn().mockResolvedValue(undefined)
  Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
  return writeText
}

function restoreClipboard() {
  Reflect.deleteProperty(navigator, 'clipboard')
}

describe('MessageList rendering', () => {
  it('renders_the_empty_state_when_no_items_exist', () => {
    render(<MessageList items={[]} />)

    expect(screen.getByRole('log')).toHaveTextContent('暂无消息，发送第一条消息开始对话。')
  })

  it('renders_user_and_assistant_messages_in_arrival_order', () => {
    const items: ChatItem[] = [
      { kind: 'message', id: 'u-1', role: 'user', content: '帮我重复 ping' },
      { kind: 'message', id: 'a-1', role: 'assistant', content: 'ping' },
    ]
    render(<MessageList items={items} />)

    const log = screen.getByRole('log')
    expect(log).toHaveTextContent('帮我重复 ping')
    expect(log).toHaveTextContent('ping')
    expect(screen.getByText('你')).toBeInTheDocument()
    expect(screen.getByText('助手')).toBeInTheDocument()
  })

  it('renders_model_markdown_as_escaped_nodes_never_as_raw_html', () => {
    const items: ChatItem[] = [
      {
        kind: 'message',
        id: 'a-1',
        role: 'assistant',
        content: '<img src=x onerror="alert(1)">',
      },
    ]
    render(<MessageList items={items} />)

    expect(screen.getByRole('log').querySelector('img')).toBeNull()
    expect(screen.getByRole('log')).toHaveTextContent('<img src=x onerror="alert(1)">')
  })

  it('renders_a_taskrun_user_message_as_a_notice_instead_of_a_user_bubble', () => {
    const items: ChatItem[] = [
      {
        kind: 'message',
        id: 'u-1',
        role: 'user',
        name: 'taskrun',
        content: '[taskrun] Background task t-1 finished: completed. Summary: 3 files changed.',
      },
    ]
    render(<MessageList items={items} />)

    expect(screen.getByRole('log')).toHaveTextContent(
      '[taskrun] Background task t-1 finished: completed. Summary: 3 files changed.',
    )
    const notice = screen.getByRole('log').querySelector('[data-taskrun-notice="true"]')
    expect(notice).not.toBeNull()
    expect(within(notice as HTMLElement).getByText('任务结果')).toBeInTheDocument()
    // 不走用户气泡：没有「你」角色标签，也没有「复制提问」动作。
    expect(screen.queryByText('你')).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '复制提问' })).not.toBeInTheDocument()
  })

  it('renders_taskrun_notice_text_as_plain_text_nodes_never_as_raw_html', () => {
    const items: ChatItem[] = [
      {
        kind: 'message',
        id: 'u-1',
        role: 'user',
        name: 'taskrun',
        content: '<b>bold</b> <img src=x onerror="alert(1)">',
      },
    ]
    render(<MessageList items={items} />)

    const log = screen.getByRole('log')
    expect(log.querySelector('b')).toBeNull()
    expect(log.querySelector('img')).toBeNull()
    expect(log).toHaveTextContent('<b>bold</b> <img src=x onerror="alert(1)">')
  })

  it('renders_user_messages_without_the_taskrun_name_as_the_regular_bubble', () => {
    const items: ChatItem[] = [
      { kind: 'message', id: 'u-1', role: 'user', name: 'user', content: 'explicit user name' },
      { kind: 'message', id: 'u-2', role: 'user', name: 'U4d616242legacy-key', content: 'legacy user key' },
      { kind: 'message', id: 'u-3', role: 'user', content: 'no name at all' },
    ]
    render(<MessageList items={items} />)

    const log = screen.getByRole('log')
    expect(log).toHaveTextContent('explicit user name')
    expect(log).toHaveTextContent('legacy user key')
    expect(log).toHaveTextContent('no name at all')
    expect(screen.getAllByText('你')).toHaveLength(3)
    expect(log.querySelector('[data-taskrun-notice="true"]')).toBeNull()
  })

  it('copies_the_user_question_from_the_hover_action', async () => {
    const user = userEvent.setup()
    const writeText = stubClipboard()
    try {
      const items: ChatItem[] = [{ kind: 'message', id: 'u-1', role: 'user', content: '帮我重复 ping' }]
      render(<MessageList items={items} />)

      const article = screen.getByText('帮我重复 ping').closest('article')
      await user.click(within(article as HTMLElement).getByRole('button', { name: '复制提问' }))
      expect(writeText).toHaveBeenCalledWith('帮我重复 ping')
    } finally {
      restoreClipboard()
    }
  })

  it('renders_assistant_markdown_and_copies_the_source', async () => {
    const user = userEvent.setup()
    const writeText = stubClipboard()
    try {
      const items: ChatItem[] = [
        { kind: 'message', id: 'a-1', role: 'assistant', content: '**加粗** 与 `code`' },
      ]
      render(<MessageList items={items} />)

      expect(screen.getByRole('log').querySelector('[data-streamdown="strong"]')).toHaveTextContent('加粗')
      // 复制选项默认收在图标弹框里，悬浮图标后展开。
      expect(screen.queryByRole('button', { name: '复制原文' })).toBeNull()
      await user.hover(screen.getByRole('button', { name: '复制回答' }))
      await user.click(await screen.findByRole('button', { name: '复制原文' }))
      expect(writeText).toHaveBeenCalledWith('**加粗** 与 `code`')
    } finally {
      restoreClipboard()
    }
  })

  it('copies_the_whole_rendered_answer_from_the_bottom_toolbar', async () => {
    const user = userEvent.setup()
    const writeText = stubClipboard()
    try {
      const items: ChatItem[] = [
        { kind: 'message', id: 'a-1', role: 'assistant', content: '**加粗** 与 `code`' },
      ]
      render(<MessageList items={items} />)

      // 回答底部只有一个复制入口按钮（无 toolbar 语义）。
      await user.hover(screen.getByRole('button', { name: '复制回答' }))
      await user.click(await screen.findByRole('button', { name: '复制全文' }))
      expect(writeText).toHaveBeenCalledWith('加粗 与 code')
    } finally {
      restoreClipboard()
    }
  })

  it('copies_reasoning_source_from_the_fold_header', async () => {
    const user = userEvent.setup()
    const writeText = stubClipboard()
    try {
      const items: ChatItem[] = [
        { kind: 'reasoning', id: 'r-1', content: '先想 **一下**', streaming: false },
      ]
      render(<MessageList items={items} />)

      await user.click(screen.getByRole('button', { name: '展开运行过程' }))
      await user.click(screen.getByRole('button', { name: '复制原文' }))
      expect(writeText).toHaveBeenCalledWith('先想 **一下**')
    } finally {
      restoreClipboard()
    }
  })

  it('exposes_streamdown_copy_controls_for_code_blocks', async () => {
    const items: ChatItem[] = [
      { kind: 'message', id: 'a-1', role: 'assistant', content: '```js\nconst a = 1\n```' },
    ]
    render(<MessageList items={items} />)

    expect(await screen.findByRole('button', { name: '复制代码' })).toBeInTheDocument()
  })

  it('shows_tool_call_summary_and_reveals_args_and_result_in_the_fold', async () => {
    const user = userEvent.setup()
    const items: ChatItem[] = [
      { kind: 'tool', toolCallId: 'call-1', name: 'echo', argsText: '{"text":"ping"}', result: 'ping', done: true },
    ]
    render(<MessageList items={items} />)

    await user.click(screen.getByRole('button', { name: '展开运行过程' }))
    const summary = screen.getByText(/调用 echo/)
    // 折叠内容默认不挂载，展开后参数与结果可见。
    expect(screen.queryByText('{"text":"ping"}')).not.toBeInTheDocument()
    await user.click(summary)
    expect(summary.closest('[aria-expanded]')).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByText('参数')).toBeInTheDocument()
    expect(screen.getByText('结果')).toBeInTheDocument()
  })

  it('copies_tool_arguments_and_results_from_the_expanded_card', async () => {
    const user = userEvent.setup()
    const writeText = stubClipboard()
    try {
      const items: ChatItem[] = [
        { kind: 'tool', toolCallId: 'call-1', name: 'echo', argsText: '{"text":"ping"}', result: 'ping', done: true },
      ]
      render(<MessageList items={items} />)

      await user.click(screen.getByRole('button', { name: '展开运行过程' }))
      await user.click(screen.getByText(/调用 echo/))
      await user.click(screen.getByRole('button', { name: '复制参数' }))
      await user.click(screen.getByRole('button', { name: '复制结果' }))

      expect(writeText).toHaveBeenNthCalledWith(1, '{"text":"ping"}')
      expect(writeText).toHaveBeenNthCalledWith(2, 'ping')
    } finally {
      restoreClipboard()
    }
  })

  it('renders_a_fenced_json_result_as_a_json_tree', async () => {
    const user = userEvent.setup()
    const items: ChatItem[] = [
      { kind: 'tool', toolCallId: 'call-1', name: 'echo', argsText: '', result: '```json\n{"a":1}\n```', done: true },
    ]
    const { container } = render(<MessageList items={items} />)

    await user.click(screen.getByRole('button', { name: '展开运行过程' }))
    await user.click(screen.getByText(/调用 echo/))
    expect(container.querySelector('[role="tree"]')).not.toBeNull()
    expect(screen.queryByText('```json')).not.toBeInTheDocument()
  })

  it('renders_a_double_encoded_json_result_as_a_tree_and_copies_the_raw_text', async () => {
    const user = userEvent.setup()
    const writeText = stubClipboard()
    try {
      const raw = JSON.stringify(JSON.stringify({ a: 1 }))
      const items: ChatItem[] = [
        { kind: 'tool', toolCallId: 'call-1', name: 'echo', argsText: '', result: raw, done: true },
      ]
      const { container } = render(<MessageList items={items} />)

      await user.click(screen.getByRole('button', { name: '展开运行过程' }))
      await user.click(screen.getByText(/调用 echo/))
      expect(container.querySelector('[role="tree"]')).not.toBeNull()
      // 复制始终取未加工原文（二次编码的外层字符串），不取解析后的内层。
      await user.click(screen.getByRole('button', { name: '复制结果' }))
      expect(writeText).toHaveBeenCalledWith(raw)
    } finally {
      restoreClipboard()
    }
  })

  it('renders_settled_reasoning_collapsed_and_reveals_its_text_on_expand', async () => {
    const user = userEvent.setup()
    const items: ChatItem[] = [
      { kind: 'reasoning', id: 'r-1', content: '先比对上下文', streaming: false },
    ]
    render(<MessageList items={items} />)

    await user.click(screen.getByRole('button', { name: '展开运行过程' }))
    const summary = screen.getByText('思考内容')
    expect(screen.queryByText('先比对上下文')).not.toBeInTheDocument()
    await user.click(summary)
    expect(summary.closest('[aria-expanded]')).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByText('先比对上下文')).toBeInTheDocument()
  })

  it('places_the_reasoning_block_under_the_assistant_turn', async () => {
    const user = userEvent.setup()
    const items: ChatItem[] = [
      { kind: 'message', id: 'u-1', role: 'user', content: '问' },
      { kind: 'reasoning', id: 'r-1', content: '先想一想', streaming: false },
      { kind: 'message', id: 'a-1', role: 'assistant', content: '答' },
    ]
    render(<MessageList items={items} />)

    await user.click(screen.getByRole('button', { name: '展开运行过程' }))
    const article = screen.getByText('思考内容').closest('article')
    expect(article).toHaveAttribute('data-role', 'assistant')
    expect(article).toHaveTextContent('助手')
    expect(article).toHaveTextContent('答')
    expect(screen.getByText('你').closest('article')).not.toBe(article)
  })

  it('collapses_a_settled_multi_step_run_into_a_counted_summary_row', async () => {
    const user = userEvent.setup()
    const items: ChatItem[] = [
      { kind: 'message', id: 'u-1', role: 'user', content: '问' },
      { kind: 'reasoning', id: 'r-1', content: '第一轮思考', streaming: false },
      { kind: 'tool', toolCallId: 'call-1', name: 'discover_tools', argsText: '', result: 'ok', done: true },
      { kind: 'reasoning', id: 'r-2', content: '第二轮思考', streaming: false },
      { kind: 'tool', toolCallId: 'call-2', name: 'echo', argsText: '', result: 'pong', done: true },
      { kind: 'message', id: 'a-1', role: 'assistant', content: '答' },
    ]
    render(<MessageList items={items} />)

    // 连续多轮「思考 → 工具」共用段首一个「助手」标签，不逐轮重复。
    expect(screen.getAllByText('助手')).toHaveLength(1)
    // 运行终态后聚合框收起：一行分类计数摘要，卡片不挂载。
    const summary = screen.getByRole('button', { name: '展开运行过程' })
    expect(summary).toHaveTextContent('思考 2 次')
    expect(summary).toHaveTextContent('工具 2 次')
    expect(screen.queryByText('思考内容')).not.toBeInTheDocument()
    expect(screen.queryByText(/调用 discover_tools/)).not.toBeInTheDocument()
    // 展开后时间线内思考卡与工具卡按流内时序可见，正文保持在时间线之外。
    await user.click(summary)
    expect(screen.getByRole('button', { name: '收起运行过程' })).toBeInTheDocument()
    expect(screen.getAllByText('思考内容')).toHaveLength(2)
    expect(screen.getByText(/调用 discover_tools/)).toBeInTheDocument()
    expect(screen.getByText(/调用 echo/)).toBeInTheDocument()
    const article = screen.getAllByText('思考内容')[0]!.closest('article')
    expect(article).toHaveAttribute('data-role', 'assistant')
    expect(article).toHaveTextContent('答')
  })

  it('aggregates_a_single_step_run_into_the_process_box', async () => {
    const user = userEvent.setup()
    const items: ChatItem[] = [
      { kind: 'reasoning', id: 'r-1', content: '先想一想', streaming: false },
      { kind: 'message', id: 'a-1', role: 'assistant', content: '答' },
    ]
    render(<MessageList items={items} />)

    // 过程一律收进聚合框：单步骤也不例外，主轴只留摘要行与正文。
    const summary = screen.getByRole('button', { name: '展开运行过程' })
    expect(summary).toHaveTextContent('思考 1 次')
    expect(screen.queryByText('思考内容')).not.toBeInTheDocument()
    await user.click(summary)
    expect(screen.getByText('思考内容')).toBeInTheDocument()
    expect(screen.getByText('答')).toBeInTheDocument()
  })

  it('shows_a_live_line_while_streaming_and_stays_collapsed', () => {
    const items: ChatItem[] = [
      { kind: 'reasoning', id: 'r-1', content: '第一轮思考', streaming: false },
      { kind: 'tool', toolCallId: 'call-1', name: 'discover_tools', argsText: '', result: 'ok', done: true },
      { kind: 'reasoning', id: 'r-2', content: '思考中'.repeat(30), streaming: true },
    ]
    render(<MessageList items={items} running />)

    // 运行中聚合框默认收起：摘要行单行推进显示最新流式内容尾部，不显示
    // 分类计数，卡片不挂载，也不追加「正在思考」载入提示。
    const summary = screen.getByRole('button', { name: '展开运行过程' })
    expect(summary).toHaveTextContent('思考中')
    expect(summary).not.toHaveTextContent('思考 2 次')
    expect(screen.queryByText('思考内容')).not.toBeInTheDocument()
    expect(screen.queryByText('正在思考…')).not.toBeInTheDocument()
  })

  it('falls_back_to_counts_while_idle_between_steps_and_answer_streaming', () => {
    const items: ChatItem[] = [
      { kind: 'reasoning', id: 'r-1', content: '第一轮思考', streaming: false },
      { kind: 'tool', toolCallId: 'call-1', name: 'echo', argsText: '', result: 'ok', done: true },
      { kind: 'message', id: 'a-1', role: 'assistant', content: 'partial', streaming: true },
    ]
    render(<MessageList items={items} running />)

    // 无活动成员（步骤间隙 / 正文流式）：摘要行回落分类计数，聚合框保持
    // 收起，正文气泡正常流式。
    const summary = screen.getByRole('button', { name: '展开运行过程' })
    expect(summary).toHaveTextContent('思考 1 次')
    expect(summary).toHaveTextContent('工具 1 次')
    expect(screen.queryByText('思考内容')).not.toBeInTheDocument()
    expect(screen.getByText('partial')).toBeInTheDocument()
  })

  it('keeps_a_manually_expanded_box_open_after_the_run_settles', async () => {
    const user = userEvent.setup()
    const liveItems: ChatItem[] = [{ kind: 'reasoning', id: 'r-1', content: '第一轮思考', streaming: true }]
    const settledItems: ChatItem[] = [
      { kind: 'reasoning', id: 'r-1', content: '第一轮思考', streaming: false },
      { kind: 'message', id: 'a-1', role: 'assistant', content: '答' },
    ]
    const { rerender } = render(<MessageList items={liveItems} running />)

    await user.click(screen.getByRole('button', { name: '展开运行过程' }))
    // 展开后流式思考卡挂载（头部为思考中载入态）。
    expect(screen.getByRole('button', { name: '收起运行过程' })).toBeInTheDocument()
    expect(screen.getByText('正在思考…')).toBeInTheDocument()
    // 用户手动展开的聚合框在运行终态后保持展开，不被自动收起。
    rerender(<MessageList items={settledItems} />)
    expect(screen.getByRole('button', { name: '收起运行过程' })).toBeInTheDocument()
    expect(screen.getByText('思考内容')).toBeInTheDocument()
  })

  it('folds_interleaved_assistant_texts_into_the_box_and_keeps_only_the_trailing_answer', async () => {
    const user = userEvent.setup()
    const items: ChatItem[] = [
      { kind: 'message', id: 'u-1', role: 'user', content: '问' },
      { kind: 'reasoning', id: 'r-1', content: '第一轮思考', streaming: false },
      { kind: 'tool', toolCallId: 'call-1', name: 'echo', argsText: '', result: 'ok', done: true },
      { kind: 'message', id: 'm-1', role: 'assistant', content: '第 1 次查询：' },
      { kind: 'reasoning', id: 'r-2', content: '第二轮思考', streaming: false },
      { kind: 'tool', toolCallId: 'call-2', name: 'echo', argsText: '', result: 'pong', done: true },
      { kind: 'message', id: 'm-2', role: 'assistant', content: '最终回答' },
    ]
    render(<MessageList items={items} />)

    // 只有尾部连续的助手正文是最终回答，直接可见；中间正文收进聚合框，
    // 不再以独立气泡割裂主轴。
    expect(screen.getByText('最终回答')).toBeInTheDocument()
    expect(screen.queryByText('第 1 次查询：')).not.toBeInTheDocument()
    const summary = screen.getByRole('button', { name: '展开运行过程' })
    expect(summary).toHaveTextContent('思考 2 次')
    expect(summary).toHaveTextContent('工具 2 次')
    expect(summary).toHaveTextContent('输出 1 段')
    // 展开聚合框后中间正文以与主轴一致的回答气泡呈现（复用 AnswerEntry，
    // 含同款复制全文/复制原文工具栏）。
    await user.click(summary)
    expect(screen.getByText('第 1 次查询：')).toBeInTheDocument()
    expect(screen.queryByText('输出内容')).not.toBeInTheDocument()
    expect(screen.getAllByRole('button', { name: '复制回答' })).toHaveLength(2)
  })

  it('folds_a_streaming_mid_run_text_into_the_box_once_the_run_continues', () => {
    const items: ChatItem[] = [
      { kind: 'reasoning', id: 'r-1', content: '第一轮思考', streaming: false },
      { kind: 'tool', toolCallId: 'call-1', name: 'echo', argsText: '', result: 'ok', done: true },
      { kind: 'message', id: 'm-1', role: 'assistant', content: '正在输出中间结果', streaming: true },
      { kind: 'reasoning', id: 'r-2', content: '第二段思考', streaming: true },
    ]
    render(<MessageList items={items} running />)

    // m-1 之后运行继续产生思考：它不再是尾部回答而是过程输出，收进聚合
    // 框并计入「输出 N 段」，主轴与推进行都不再显示它，最新活动（第二段
    // 思考）占据推进行。
    expect(screen.getByRole('button', { name: '展开运行过程' })).toHaveTextContent('第二段思考')
    expect(screen.queryByText('正在输出中间结果')).not.toBeInTheDocument()
    expect(screen.queryByText('输出内容')).not.toBeInTheDocument()
    expect(screen.queryByText('正在思考…')).not.toBeInTheDocument()
  })

  it('expands_inner_cards_from_the_collapsed_timeline_and_collapses_back', async () => {
    const user = userEvent.setup()
    const items: ChatItem[] = [
      { kind: 'reasoning', id: 'r-1', content: '第一轮思考', streaming: false },
      { kind: 'tool', toolCallId: 'call-1', name: 'echo', argsText: '{"text":"ping"}', result: 'ping', done: true },
      { kind: 'reasoning', id: 'r-2', content: '第二轮思考', streaming: false },
    ]
    const { container } = render(<MessageList items={items} />)

    await user.click(screen.getByRole('button', { name: '展开运行过程' }))
    // 时间线内条目保留各自的展开与详情能力（参数以 JSON 树呈现）。
    await user.click(screen.getByText(/调用 echo/))
    expect(screen.getByText('参数')).toBeInTheDocument()
    expect(container.querySelector('[role="tree"]')).not.toBeNull()
    // 整行可从展开态收起，时间线整体卸载。
    await user.click(screen.getByRole('button', { name: '收起运行过程' }))
    expect(screen.queryByText('思考内容')).not.toBeInTheDocument()
  })

  it('shows_streaming_reasoning_as_the_live_line_of_the_process_box', () => {
    const items: ChatItem[] = [{ kind: 'reasoning', id: 'r-1', content: '思考中的内容', streaming: true }]
    render(<MessageList items={items} />)

    // 流式思考以推进式单行呈现在聚合框摘要行上，卡片不挂载。
    const summary = screen.getByRole('button', { name: '展开运行过程' })
    expect(summary).toHaveTextContent('思考中的内容')
    expect(screen.queryByText('思考内容')).not.toBeInTheDocument()
    expect(screen.queryByText('正在思考…')).not.toBeInTheDocument()
  })

  it('renders_a_trailing_thinking_indicator_while_running_without_streaming_items', () => {
    const items: ChatItem[] = [{ kind: 'message', id: 'u-1', role: 'user', content: '问' }]
    render(<MessageList items={items} running />)

    expect(screen.getByRole('status')).toHaveTextContent('正在思考…')
  })

  it('omits_the_trailing_indicator_while_a_text_message_streams', () => {
    const items: ChatItem[] = [
      { kind: 'message', id: 'a-1', role: 'assistant', content: 'partial', streaming: true },
    ]
    render(<MessageList items={items} running />)

    expect(screen.queryByText('正在思考…')).not.toBeInTheDocument()
    expect(screen.getByRole('log').querySelector('[data-streaming="true"]')).not.toBeNull()
  })

  it('shows_the_running_tool_as_the_live_line_and_omits_the_trailing_indicator', () => {
    const items: ChatItem[] = [
      { kind: 'tool', toolCallId: 'call-1', name: 'echo', argsText: '', result: null, done: false },
    ]
    render(<MessageList items={items} running />)

    expect(screen.getByText('正在调用 echo')).toBeInTheDocument()
    expect(screen.queryByText('正在思考…')).not.toBeInTheDocument()
    expect(screen.queryByText('思考内容')).not.toBeInTheDocument()
  })

  it('cascades_collapse_on_ctrl_click_of_a_json_node', async () => {
    const user = userEvent.setup()
    const items: ChatItem[] = [
      {
        kind: 'tool',
        toolCallId: 'call-1',
        name: 'f',
        argsText: JSON.stringify({ a: { b: { c: 1 } }, d: 2 }),
        result: null,
        done: true,
      },
    ]
    const { container } = render(<MessageList items={items} />)
    await user.click(screen.getByRole('button', { name: '展开运行过程' }))
    await user.click(screen.getByText(/调用 f/))

    const tree = container.querySelector('[role="tree"]')
    expect(tree).not.toBeNull()
    // 根级默认展开：存在恰好一个展开态节点按钮。
    expect(tree!.querySelectorAll('[role="button"][aria-expanded="true"]')).toHaveLength(1)

    // Ctrl + 点击整棵 JSON 级联收起，所有展开态按钮消失。
    fireEvent.click(tree!, { ctrlKey: true })
    expect(tree!.querySelectorAll('[role="button"][aria-expanded="true"]')).toHaveLength(0)
  })

  it('cascades_expand_on_ctrl_click_of_a_collapsed_json_node', async () => {
    const items: ChatItem[] = [
      {
        kind: 'tool',
        toolCallId: 'call-1',
        name: 'f',
        argsText: JSON.stringify({ a: { b: { c: 1 } }, d: 2 }),
        result: null,
        done: true,
      },
    ]
    const { container } = render(<MessageList items={items} />)
    fireEvent.click(screen.getByRole('button', { name: '展开运行过程' }))
    fireEvent.click(screen.getByText(/调用 f/))

    const tree = container.querySelector<HTMLElement>('[role="tree"]')!
    const aItem = within(tree).getByText(/"a"/).closest('[role="treeitem"]')!
    // a 这一支默认收起：其范围内无展开态按钮。
    expect(aItem.querySelectorAll('[role="button"][aria-expanded="true"]')).toHaveLength(0)

    // Ctrl + 点击 a：级联展开 a 及其整棵子树（a、b 两个可展开节点）。
    fireEvent.click(within(tree).getByText(/"a"/), { ctrlKey: true })
    expect(aItem.querySelectorAll('[role="button"][aria-expanded="true"]')).toHaveLength(2)
  })
})
