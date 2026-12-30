import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { EventType } from '@ag-ui/client'
import { MemoryRouter, Route, Routes } from 'react-router'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { LoginReply } from '../api/types'
import { clearSession, setSession } from '../auth/store'

vi.mock('../api/agentSessions', () => ({
  fetchAgentSessions: vi.fn(),
}))
vi.mock('../agui/dialogue', async (importOriginal) => ({
  // 树投影纯函数（mainlineQuestions / forkGroupOf）保留真实现，仅替换
  // 网络端点。
  ...(await importOriginal<typeof import('../agui/dialogue')>()),
  fetchDialogueThreads: vi.fn(async () => []),
  fetchDialogueTree: vi.fn(async () => ({ threadId: '', nodes: [], mainline: [] })),
  fetchDialogueHistory: vi.fn(async () => []),
  consumeDialogueHistory: vi.fn(async (_threadId: string, handlers: { onSnapshot: (items: never[]) => void; onEvent: (event: never) => void }) => {
    // 默认无在途运行：仅快照回调后立即结束（跟流关闭）。
    handlers.onSnapshot([])
  }),
  createDialogueQuestion: vi.fn(async () => ({
    nodeId: 'node-test-1',
  })),
  renameDialogueThread: vi.fn(async () => undefined),
  switchDialogueMainline: vi.fn(),
}))
vi.mock('../agui/history', () => ({
  fetchHistorySnapshot: vi.fn(),
}))
vi.mock('../agui/confirmation', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../agui/confirmation')>()),
  fetchPendingConfirmations: vi.fn(),
  decideConfirmation: vi.fn(),
}))
vi.mock('../agui/agent', () => ({
  createChatAgent: vi.fn(),
}))
vi.mock('../agui/cancel', () => ({
  cancelRun: vi.fn(),
}))
vi.mock('../api/session', () => ({
  logout: vi.fn(),
}))

import { fetchAgentSessions } from '../api/agentSessions'
import { logout } from '../api/session'
import {
  consumeDialogueHistory,
  createDialogueQuestion,
  fetchDialogueHistory,
  fetchDialogueThreads,
  fetchDialogueTree,
  renameDialogueThread,
  switchDialogueMainline,
  type DialogueTree,
} from '../agui/dialogue'
import { fetchHistorySnapshot } from '../agui/history'
import { AlreadyDecidedError, decideConfirmation, fetchPendingConfirmations } from '../agui/confirmation'
import { cancelRun } from '../agui/cancel'
import { createChatAgent } from '../agui/agent'
import { ThemeProvider } from '../components/theme-provider'
import { ChatPage } from './ChatPage'
import type { ChatItem, ToolConfirmationPayload } from '../agui/events'

const mockFetchSessions = vi.mocked(fetchAgentSessions)
const mockFetchHistory = vi.mocked(fetchHistorySnapshot)
const mockFetchDialogueHistory = vi.mocked(fetchDialogueHistory)
const mockFetchPending = vi.mocked(fetchPendingConfirmations)
const mockDecide = vi.mocked(decideConfirmation)
const mockCancelRun = vi.mocked(cancelRun)
const mockCreateAgent = vi.mocked(createChatAgent)
const mockLogout = vi.mocked(logout)
const mockRenameThread = vi.mocked(renameDialogueThread)
const mockFetchThreads = vi.mocked(fetchDialogueThreads)

function loginReply(): LoginReply {
  return {
    tokenType: 'Bearer',
    accessToken: 'access-1',
    refreshToken: 'refresh-1',
    expiresAt: '2026-01-01T00:00:00Z',
    user: { id: '7', tenantId: 't-1', name: 'alice', nickname: 'Alice' },
  }
}

// AgentSubscriberLike 是 runAgent 订阅器参数的最小测试镜像：页面只依赖
// onEvent / onRunFailed 回调。
type AgentSubscriberLike = {
  onEvent?: (params: { event: unknown }) => void
  onRunFailed?: (params: { error: Error }) => void
}

function agentStub() {
  return {
    addMessage: vi.fn(),
    runAgent: vi.fn<(input?: unknown, subscriber?: AgentSubscriberLike) => Promise<unknown>>(
      async () => ({}),
    ),
    abortRun: vi.fn(),
  }
}

beforeEach(() => {
  setSession(loginReply())
  mockFetchSessions.mockResolvedValue([
    { id: 'thread-aaaa-1', createdAt: '2026-01-01T00:00:00Z', updatedAt: '2026-01-01T02:00:00Z' },
    { id: 'thread-bbbb-2', createdAt: '2026-01-02T00:00:00Z', updatedAt: '2026-01-02T02:00:00Z' },
  ])
  mockFetchHistory.mockResolvedValue([])
  mockFetchPending.mockResolvedValue([])
})

afterEach(() => {
  cleanup()
  clearSession()
  localStorage.removeItem('grape.thinking')
  vi.resetAllMocks()
})

function renderChat() {
  return render(
    <MemoryRouter>
      <ThemeProvider>
        <ChatPage />
      </ThemeProvider>
    </MemoryRouter>,
  )
}

describe('ChatPage session list', () => {
  it('loads_and_renders_owned_sessions_with_metadata_on_mount', async () => {
    renderChat()

    const list = await screen.findByLabelText('会话列表')
    expect(mockFetchSessions).toHaveBeenCalledTimes(1)
    expect(list).toHaveTextContent('会话 thread-a')
    expect(list).toHaveTextContent('会话 thread-b')
  })

  it('shows_a_readable_alert_when_the_session_list_fails', async () => {
    mockFetchSessions.mockRejectedValue(new Error('backend down'))
    renderChat()

    expect(await screen.findByRole('alert')).toHaveTextContent('会话列表加载失败：backend down')
  })
})

describe('ChatPage session naming', () => {
  it('shows_the_business_name_and_falls_back_to_short_id', async () => {
    mockFetchSessions.mockResolvedValue([
      { id: 'thread-aaaa-1', name: '季度复盘', createdAt: '2026-01-01T00:00:00Z', updatedAt: '2026-01-01T02:00:00Z' },
      { id: 'thread-bbbb-2', name: '', createdAt: '2026-01-02T00:00:00Z', updatedAt: '2026-01-02T02:00:00Z' },
    ])
    renderChat()

    const list = await screen.findByLabelText('会话列表')
    expect(list).toHaveTextContent('季度复盘')
    expect(list).toHaveTextContent('会话 thread-b')
    expect(list).not.toHaveTextContent('会话 thread-a')
    expect(screen.getByText('季度复盘')).toHaveAttribute('title', '季度复盘')
    expect(screen.getByText('会话 thread-b')).toHaveAttribute('title', '会话 thread-b')
  })

  it('keeps_name_from_threads_when_session_meta_lacks_it', async () => {
    mockFetchSessions.mockResolvedValue([
      { id: 'thread-aaaa-1', createdAt: '2026-01-01T00:00:00Z', updatedAt: '2026-01-01T05:00:00Z' },
    ])
    mockFetchThreads.mockResolvedValue([
      { id: 'thread-aaaa-1', name: '树侧名称', createdAt: '2026-01-01T00:00:00Z', updatedAt: '2026-01-01T02:00:00Z' },
    ])
    renderChat()

    const list = await screen.findByLabelText('会话列表')
    expect(list).toHaveTextContent('树侧名称')
    expect(list).not.toHaveTextContent('会话 thread-a')
  })

  it('renames_the_session_and_updates_the_sidebar', async () => {
    const user = userEvent.setup()
    mockFetchSessions.mockResolvedValue([
      { id: 'thread-aaaa-1', name: '季度复盘', createdAt: '2026-01-01T00:00:00Z', updatedAt: '2026-01-01T02:00:00Z' },
    ])
    renderChat()

    await screen.findByLabelText('会话列表')
    await user.click(screen.getByRole('button', { name: '重命名会话 季度复盘' }))
    await user.click(await screen.findByRole('menuitem', { name: '重命名' }))
    const dialog = await screen.findByRole('dialog')
    const input = within(dialog).getByLabelText('会话名称')
    await user.clear(input)
    await user.type(input, '  新季度复盘  ')
    await user.click(within(dialog).getByRole('button', { name: '保存' }))

    await waitFor(() => expect(mockRenameThread).toHaveBeenCalledWith('thread-aaaa-1', '新季度复盘'))
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument())
    expect(screen.getByLabelText('会话列表')).toHaveTextContent('新季度复盘')
  })

  it('keeps_the_dialog_open_with_an_error_when_rename_fails', async () => {
    const user = userEvent.setup()
    mockFetchSessions.mockResolvedValue([
      { id: 'thread-aaaa-1', name: '季度复盘', createdAt: '2026-01-01T00:00:00Z', updatedAt: '2026-01-01T02:00:00Z' },
    ])
    mockRenameThread.mockRejectedValueOnce(new Error('thread not found'))
    renderChat()

    await screen.findByLabelText('会话列表')
    await user.click(screen.getByRole('button', { name: '重命名会话 季度复盘' }))
    await user.click(await screen.findByRole('menuitem', { name: '重命名' }))
    const dialog = await screen.findByRole('dialog')
    await user.click(within(dialog).getByRole('button', { name: '保存' }))

    expect(await within(dialog).findByText('thread not found')).toBeInTheDocument()
    expect(screen.getByLabelText('会话列表')).toHaveTextContent('季度复盘')
  })
})

describe('ChatPage thread switching', () => {
  it('switches_thread_and_reloads_history_when_a_session_is_selected', async () => {
    const user = userEvent.setup()
    const items: ChatItem[] = [{ kind: 'message', id: 'u-1', role: 'user', content: '旧会话消息' }]
    mockFetchHistory.mockImplementation(async (threadId) => (threadId === 'thread-bbbb-2' ? items : []))
    renderChat()

    await screen.findByLabelText('会话列表')
    // 初始会话不在列表内：点击列表中的第二个会话切换 thread。
    await user.click(screen.getByRole('button', { name: /会话 thread-b/ }))

    await waitFor(() => expect(mockFetchHistory).toHaveBeenLastCalledWith('thread-bbbb-2'))
    await waitFor(() => expect(screen.getByRole('button', { name: /会话 thread-b/ })).toHaveAttribute(
      'aria-current',
      'true',
    ))
    await screen.findByText('旧会话消息')
  })

  it('starts_a_new_thread_when_the_new_session_button_is_clicked', async () => {
    const user = userEvent.setup()
    renderChat()

    await screen.findByLabelText('会话列表')
    const historyCallsBefore = mockFetchHistory.mock.calls.length
    await user.click(screen.getByRole('button', { name: '新建会话' }))

    await waitFor(() => expect(mockFetchHistory.mock.calls.length).toBeGreaterThan(historyCallsBefore))
    const latestThreadId = mockFetchHistory.mock.calls.at(-1)?.[0]
    expect(latestThreadId).not.toBe('thread-aaaa-1')
    expect(latestThreadId).not.toBe('thread-bbbb-2')
  })
})

describe('ChatPage history follow recovery', () => {
  it('settles_running_and_allows_resending_when_the_follow_stream_rejects', async () => {
    const user = userEvent.setup()
    // 树化会话：历史走 consumeDialogueHistory 跟流。
    vi.mocked(fetchDialogueTree).mockResolvedValue({
      threadId: 'thread-tree',
      nodes: [
        {
          nodeId: 'n1',
          parentId: '',
          kind: 'q',
          content: '第一个问题',
          runId: 'run-1',
          siblingOrder: 1,
          selected: true,
          createdAt: '2026-01-01T00:00:00Z',
        },
      ],
      mainline: ['n1'],
    })
    vi.mocked(consumeDialogueHistory).mockImplementation(async (_threadId, handlers) => {
      handlers.onSnapshot([
        { kind: 'message', id: 'u-1', role: 'user', content: '第一个问题' },
      ] as never)
      // 在途运行的真实 RUN_STARTED 把 running 置 true，随后读取因断网
      // reject：running 只能由 catch 收口。
      handlers.onEvent({ type: EventType.RUN_STARTED, threadId: 'thread-tree', runId: 'run-live' })
      throw new Error('network gone')
    })
    const stub = agentStub()
    mockCreateAgent.mockReturnValue(stub as never)
    renderChat()

    // reject 后上报历史错误，且 running 被收口：取消按钮被发送按钮替换，
    // 发送不再被锁。
    expect(await screen.findByRole('alert')).toHaveTextContent('历史加载失败：network gone')
    expect(screen.getByRole('button', { name: '发送' })).toBeInTheDocument()

    // 收口后可再次发送。
    await user.type(screen.getByLabelText('输入消息'), 'again')
    const send = screen.getByRole('button', { name: '发送' })
    await waitFor(() => expect(send).toBeEnabled())
    await user.click(send)
    await waitFor(() => expect(stub.runAgent).toHaveBeenCalledTimes(1))
  })
})

describe('ChatPage streaming run', () => {
  it('creates_the_agent_with_current_thread_and_sends_the_user_message', async () => {
    const user = userEvent.setup()
    const stub = agentStub()
    mockCreateAgent.mockReturnValue(stub as never)
    renderChat()

    await screen.findByLabelText('会话列表')
    await user.type(screen.getByLabelText('输入消息'), 'say ping')
    await user.click(screen.getByRole('button', { name: '发送' }))

    await waitFor(() => expect(stub.runAgent).toHaveBeenCalledTimes(1))
    const [agentInput, subscriber] = stub.runAgent.mock.calls[0]
    expect(agentInput).toMatchObject({ runId: expect.any(String) })
    expect(subscriber).toHaveProperty('onEvent')
    expect(mockCreateAgent).toHaveBeenCalledWith({ threadId: expect.any(String) })
    expect(stub.addMessage).toHaveBeenCalledWith(
      expect.objectContaining({ role: 'user', name: 'user', content: 'say ping' }),
    )
    // 用户消息即时上屏。
    expect(screen.getByRole('log')).toHaveTextContent('say ping')
  })

  it('renders_a_clear_error_banner_when_the_run_fails', async () => {
    const user = userEvent.setup()
    const stub = agentStub()
    stub.runAgent.mockImplementation(async (_input, subscriber) => {
      subscriber?.onEvent?.({
        event: { type: 'RUN_ERROR', message: 'model exploded' },
      })
      return {}
    })
    mockCreateAgent.mockReturnValue(stub as never)
    renderChat()

    await screen.findByLabelText('会话列表')
    await user.type(screen.getByLabelText('输入消息'), 'say ping')
    await user.click(screen.getByRole('button', { name: '发送' }))

    expect(await screen.findByRole('alert')).toHaveTextContent('运行出错：model exploded')
  })

  it('offers_cancel_while_running_and_posts_the_active_run_id', async () => {
    const user = userEvent.setup()
    mockCancelRun.mockResolvedValue('cancelled')
    let releaseRun!: () => void
    const gate = new Promise<void>((resolve) => {
      releaseRun = resolve
    })
    const stub = agentStub()
    stub.runAgent.mockImplementation(async () => {
      await gate
      return {}
    })
    mockCreateAgent.mockReturnValue(stub as never)
    renderChat()

    await screen.findByLabelText('会话列表')
    await user.type(screen.getByLabelText('输入消息'), 'long run')
    await user.click(screen.getByRole('button', { name: '发送' }))

    const cancel = await screen.findByRole('button', { name: '取消' })
    await user.click(cancel)

    await waitFor(() => expect(mockCancelRun).toHaveBeenCalledTimes(1))
    const [threadId, runId] = mockCancelRun.mock.calls[0]
    expect(threadId).toBe(mockFetchHistory.mock.calls[0][0])
    expect(typeof runId).toBe('string')
    releaseRun()
  })
})

describe('ChatPage message scrolling', () => {
  // 设定滚动区尺寸并上报一次滚动，模拟用户当前的阅读位置。
  function placeReader(scroller: HTMLElement, scrollHeight: number, clientHeight: number, scrollTop: number) {
    Object.defineProperty(scroller, 'scrollHeight', { configurable: true, value: scrollHeight })
    Object.defineProperty(scroller, 'clientHeight', { configurable: true, value: clientHeight })
    scroller.scrollTop = scrollTop
    fireEvent.scroll(scroller)
  }

  async function startRun(user: ReturnType<typeof userEvent.setup>, stub: ReturnType<typeof agentStub>) {
    await screen.findByLabelText('会话列表')
    await user.type(screen.getByLabelText('输入消息'), 'say ping')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => expect(stub.runAgent).toHaveBeenCalledTimes(1))
    return stub.runAgent.mock.calls[0][1]
  }

  async function streamText(subscriber: AgentSubscriberLike | undefined, delta: string) {
    await act(async () => {
      subscriber?.onEvent?.({ event: { type: 'TEXT_MESSAGE_START', messageId: 'm-1', role: 'assistant' } })
      subscriber?.onEvent?.({ event: { type: 'TEXT_MESSAGE_CONTENT', messageId: 'm-1', delta } })
    })
  }

  it('follows_streaming_output_when_the_reader_is_at_the_bottom', async () => {
    const user = userEvent.setup()
    const stub = agentStub()
    mockCreateAgent.mockReturnValue(stub as never)
    renderChat()
    const subscriber = await startRun(user, stub)
    const scroller = screen.getByTestId('chat-scroll')
    placeReader(scroller, 1000, 400, 600)

    await streamText(subscriber, 'hello')

    expect(scroller.scrollTop).toBe(1000)
  })

  it('keeps_the_reading_position_when_the_reader_scrolled_up', async () => {
    const user = userEvent.setup()
    const stub = agentStub()
    mockCreateAgent.mockReturnValue(stub as never)
    renderChat()
    const subscriber = await startRun(user, stub)
    const scroller = screen.getByTestId('chat-scroll')
    placeReader(scroller, 1000, 400, 100)

    await streamText(subscriber, 'hello')

    expect(scroller.scrollTop).toBe(100)
  })

  it('resumes_following_after_the_reader_scrolls_back_to_the_bottom', async () => {
    const user = userEvent.setup()
    const stub = agentStub()
    mockCreateAgent.mockReturnValue(stub as never)
    renderChat()
    const subscriber = await startRun(user, stub)
    const scroller = screen.getByTestId('chat-scroll')
    placeReader(scroller, 1000, 400, 100)
    await streamText(subscriber, 'hello')

    placeReader(scroller, 1000, 400, 600)
    await act(async () => {
      subscriber?.onEvent?.({ event: { type: 'TEXT_MESSAGE_CONTENT', messageId: 'm-1', delta: ' again' } })
    })

    expect(scroller.scrollTop).toBe(1000)
  })
})

describe('ChatPage question navigation', () => {
  it('scrolls_to_the_selected_question_from_the_right_rail', async () => {
    mockFetchHistory.mockResolvedValue([
      { kind: 'message', id: 'u-1', role: 'user', content: '第一个问题' },
      { kind: 'message', id: 'a-1', role: 'assistant', content: '第一答' },
      { kind: 'message', id: 'u-2', role: 'user', content: '第二个问题' },
    ])
    const user = userEvent.setup()
    const scrollSpy = vi.spyOn(Element.prototype, 'scrollIntoView')
    renderChat()
    await screen.findByText('第二个问题')

    await user.hover(screen.getByRole('button', { name: '跳转到提问 2' }))
    await user.click(await screen.findByRole('button', { name: '第二个问题' }))

    const target = document.querySelector('[data-message-id="u-2"]')
    expect(target).not.toBeNull()
    expect(scrollSpy.mock.instances).toContain(target)
    expect(scrollSpy).toHaveBeenCalledWith({ block: 'start', behavior: 'smooth' })
    scrollSpy.mockRestore()
  })

  it('jumps_without_animation_when_reduced_motion_is_requested', async () => {
    mockFetchHistory.mockResolvedValue([
      { kind: 'message', id: 'u-1', role: 'user', content: '第一个问题' },
      { kind: 'message', id: 'a-1', role: 'assistant', content: '第一答' },
    ])
    const matchMedia = vi.spyOn(window, 'matchMedia').mockReturnValue({
      matches: true,
      media: '(prefers-reduced-motion: reduce)',
      onchange: null,
      addListener: () => {},
      removeListener: () => {},
      addEventListener: () => {},
      removeEventListener: () => {},
      dispatchEvent: () => false,
    } as MediaQueryList)
    const user = userEvent.setup()
    const scrollSpy = vi.spyOn(Element.prototype, 'scrollIntoView')
    renderChat()
    await screen.findByText('第一个问题')

    await user.hover(screen.getByRole('button', { name: '跳转到提问 1' }))
    await user.click(await screen.findByRole('button', { name: '第一个问题' }))

    expect(scrollSpy).toHaveBeenCalledWith({ block: 'start', behavior: 'auto' })
    scrollSpy.mockRestore()
    matchMedia.mockRestore()
  })
})

describe('ChatPage thinking intensity', () => {
  it('selects_the_intensity_from_the_click_popover_and_sends_it_with_each_run', async () => {
    const user = userEvent.setup()
    const stub = agentStub()
    mockCreateAgent.mockReturnValue(stub as never)
    renderChat()

    await screen.findByLabelText('会话列表')
    // 触发器只呈现图标与当前档位；点击弹出档位单选。
    const trigger = screen.getByRole('button', { name: '思考强度：中' })
    await user.click(trigger)
    await user.click(await screen.findByRole('radio', { name: '高' }))
    expect(localStorage.getItem('grape.thinking')).toBe('high')
    expect(screen.getByRole('button', { name: '思考强度：高' })).toBeInTheDocument()

    await user.type(screen.getByLabelText('输入消息'), 'say ping')
    await user.click(screen.getByRole('button', { name: '发送' }))

    await waitFor(() => expect(stub.runAgent).toHaveBeenCalledTimes(1))
    expect(stub.runAgent.mock.calls[0][0]).toMatchObject({ forwardedProps: { thinking: 'high' } })
  })

  it('restores_the_stored_intensity_and_sends_it', async () => {
    localStorage.setItem('grape.thinking', 'off')
    const user = userEvent.setup()
    const stub = agentStub()
    mockCreateAgent.mockReturnValue(stub as never)
    renderChat()

    await screen.findByLabelText('会话列表')
    expect(screen.getByRole('button', { name: '思考强度：关闭' })).toBeInTheDocument()
    await user.type(screen.getByLabelText('输入消息'), 'say ping')
    await user.click(screen.getByRole('button', { name: '发送' }))

    await waitFor(() => expect(stub.runAgent).toHaveBeenCalledTimes(1))
    expect(stub.runAgent.mock.calls[0][0]).toMatchObject({ forwardedProps: { thinking: 'off' } })
  })
})

describe('ChatPage settings entry', () => {
  it('navigates_to_the_settings_page_from_the_sidebar_footer', async () => {
    const user = userEvent.setup()
    render(
      <MemoryRouter initialEntries={['/']}>
        <ThemeProvider>
          <Routes>
            <Route path="/" element={<ChatPage />} />
            <Route path="/settings" element={<div>settings-target</div>} />
          </Routes>
        </ThemeProvider>
      </MemoryRouter>,
    )
    await screen.findByLabelText('会话列表')

    await user.click(screen.getByRole('link', { name: '系统设置' }))

    expect(await screen.findByText('settings-target')).toBeInTheDocument()
  })
})

describe('ChatPage logout confirmation', () => {
  it('asks_for_confirmation_before_logging_out_and_only_logs_out_on_confirm', async () => {
    const user = userEvent.setup()
    renderChat()
    await screen.findByLabelText('会话列表')

    // 打开更多菜单后点登出：只弹确认框，不触发登出。
    await user.click(screen.getByRole('button', { name: '更多操作' }))
    await user.click(await screen.findByRole('menuitem', { name: '登出' }))
    const dialog = screen.getByRole('alertdialog')
    expect(dialog).toHaveTextContent('确认登出？')
    expect(mockLogout).not.toHaveBeenCalled()

    // 取消：关框且不登出。
    await user.click(within(dialog).getByRole('button', { name: '取消' }))
    expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument()
    expect(mockLogout).not.toHaveBeenCalled()

    // 再次打开并确认：此时才登出。
    await user.click(screen.getByRole('button', { name: '更多操作' }))
    await user.click(await screen.findByRole('menuitem', { name: '登出' }))
    await user.click(
      within(screen.getByRole('alertdialog')).getByRole('button', { name: '登出' }),
    )
    await waitFor(() => expect(mockLogout).toHaveBeenCalledTimes(1))
  })
})

describe('ChatPage history convergence after decision', () => {
  // 本组用例在假定时器下运行：交互用 fireEvent（userEvent 收尾的微任务
  // 冲刷依赖 jest 专属 API，vitest 下会挂起），异步链一律以假时间推进冲刷。

  function pendingConfirmation(): ToolConfirmationPayload {
    return {
      confirmationId: 'conf-1',
      toolCallId: 'call-1',
      toolName: 'echo',
      arguments: { text: 'ping' },
      sessionId: 'thread-pending',
      status: 'pending',
      createdAt: 1,
      live: true,
    }
  }

  it('repolls_history_after_a_decision_until_adjacent_snapshots_match', async () => {
    vi.useFakeTimers()
    try {
      // 决定后服务端待确认列表不再含该项：首查返回 pending，其后为空，
      // 否则兜底查询会把已移除的卡片加回来。
      mockFetchPending.mockResolvedValueOnce([pendingConfirmation()]).mockResolvedValue([])
      mockDecide.mockResolvedValue(undefined)
      const settled: ChatItem[] = [{ kind: 'message', id: 'a-1', role: 'assistant', content: '决定后的回答' }]
      mockFetchHistory
        .mockResolvedValueOnce([]) // 挂载快照（空会话）
        .mockResolvedValueOnce(settled) // 决定后第 1 轮（1s）
        .mockResolvedValue(settled) // 决定后第 2 轮（2s）与上轮一致 → 收敛
      renderChat()
      await vi.advanceTimersByTimeAsync(0)
      await vi.advanceTimersByTimeAsync(0)
      fireEvent.click(within(screen.getByTestId('confirmation-card')).getByRole('button', { name: '批准' }))
      await vi.advanceTimersByTimeAsync(0)
      // 节奏 1s/2s/2s/3s/3s：第 2 轮与第 1 轮一致即停，其后推进不再拉取。
      await vi.advanceTimersByTimeAsync(1_000)
      await vi.advanceTimersByTimeAsync(2_000)
      await vi.advanceTimersByTimeAsync(8_000)

      expect(mockFetchHistory).toHaveBeenCalledTimes(3)
      const mountedThread = mockFetchHistory.mock.calls[0][0]
      expect(mockFetchHistory).toHaveBeenLastCalledWith(mountedThread)
      // 整表替换生效：快照内容上屏。
      expect(screen.getByRole('log')).toHaveTextContent('决定后的回答')
    } finally {
      vi.useRealTimers()
    }
  })

  it('repolls_history_after_the_already_decided_404_convergence_without_an_error', async () => {
    vi.useFakeTimers()
    try {
      mockFetchPending.mockResolvedValueOnce([pendingConfirmation()]).mockResolvedValue([])
      // 404（并发已决定）在确认卡内收敛为 onDecided 共用回调：同样触发
      // 历史重拉，且不报错打断用户。
      mockDecide.mockRejectedValue(new AlreadyDecidedError())
      mockFetchHistory.mockResolvedValue([])
      renderChat()
      await vi.advanceTimersByTimeAsync(0)
      await vi.advanceTimersByTimeAsync(0)
      fireEvent.click(within(screen.getByTestId('confirmation-card')).getByRole('button', { name: '拒绝' }))
      await vi.advanceTimersByTimeAsync(0)
      await vi.advanceTimersByTimeAsync(1_000)

      expect(mockFetchHistory).toHaveBeenCalledTimes(2)
      expect(screen.queryByRole('alert')).toBeNull()
      expect(screen.queryByTestId('confirmation-card')).toBeNull()
    } finally {
      vi.useRealTimers()
    }
  })
})

describe('ChatPage thread activity polling', () => {
  // 本组用例在假定时器下运行：交互用 fireEvent，异步链以假时间推进冲刷。
  const treeOfThreadB: DialogueTree = {
    threadId: 'thread-bbbb-2',
    nodes: [
      {
        nodeId: 'n1',
        parentId: '',
        kind: 'q',
        content: '旧提问',
        runId: 'run-1',
        siblingOrder: 1,
        selected: true,
        createdAt: '2026-01-01T00:00:00Z',
      },
    ],
    mainline: ['n1'],
  }

  async function openThreadB() {
    await vi.advanceTimersByTimeAsync(0)
    await vi.advanceTimersByTimeAsync(0)
    fireEvent.click(screen.getByRole('button', { name: /会话 thread-b/ }))
    await vi.advanceTimersByTimeAsync(0)
    await vi.advanceTimersByTimeAsync(0)
  }

  it('reloads_the_tree_thread_snapshot_when_session_activity_changes', async () => {
    vi.useFakeTimers()
    try {
      vi.mocked(fetchDialogueTree).mockResolvedValue(treeOfThreadB)
      vi.mocked(consumeDialogueHistory).mockImplementation(async (_threadId, handlers) => {
        handlers.onSnapshot([{ kind: 'message', id: 'u-1', role: 'user', content: '旧提问' }] as never)
      })
      mockFetchDialogueHistory.mockResolvedValue([
        {
          kind: 'message',
          id: 't-1',
          role: 'user',
          name: 'taskrun',
          content: '[taskrun] Background task t-9 finished: completed.',
        },
        { kind: 'message', id: 'a-1', role: 'assistant', content: '唤醒续跑回答' },
      ])
      let sessionCalls = 0
      mockFetchSessions.mockImplementation(async () => {
        sessionCalls += 1
        return [
          {
            id: 'thread-bbbb-2',
            createdAt: '2026-01-01T00:00:00Z',
            updatedAt: sessionCalls === 1 ? '2026-01-01T02:00:00Z' : '2026-01-01T02:00:05Z',
          },
        ]
      })
      renderChat()
      await vi.advanceTimersByTimeAsync(0)
      await openThreadB()
      expect(screen.getByRole('log')).toHaveTextContent('旧提问')
      expect(mockFetchDialogueHistory).not.toHaveBeenCalled()

      await vi.advanceTimersByTimeAsync(5_000)
      await vi.advanceTimersByTimeAsync(0)

      expect(mockFetchDialogueHistory).toHaveBeenCalledWith('thread-bbbb-2')
      expect(screen.getByRole('log')).toHaveTextContent('唤醒续跑回答')
      expect(screen.getByRole('log')).toHaveTextContent('任务结果')
    } finally {
      vi.useRealTimers()
    }
  })

  it('skips_history_reload_when_updated_at_is_unchanged', async () => {
    vi.useFakeTimers()
    try {
      vi.mocked(fetchDialogueTree).mockResolvedValue(treeOfThreadB)
      vi.mocked(consumeDialogueHistory).mockImplementation(async (_threadId, handlers) => {
        handlers.onSnapshot([{ kind: 'message', id: 'u-1', role: 'user', content: '旧提问' }] as never)
      })
      mockFetchSessions.mockResolvedValue([
        { id: 'thread-bbbb-2', createdAt: '2026-01-01T00:00:00Z', updatedAt: '2026-01-01T02:00:00Z' },
      ])
      renderChat()
      await vi.advanceTimersByTimeAsync(0)
      await openThreadB()

      await vi.advanceTimersByTimeAsync(5_000)

      expect(mockFetchDialogueHistory).not.toHaveBeenCalled()
      expect(screen.getByRole('log')).toHaveTextContent('旧提问')
    } finally {
      vi.useRealTimers()
    }
  })

  it('skips_activity_probe_for_a_legacy_thread_without_tree', async () => {
    vi.useFakeTimers()
    try {
      vi.mocked(fetchDialogueTree).mockResolvedValue({ threadId: 'thread-bbbb-2', nodes: [], mainline: [] })
      mockFetchHistory.mockResolvedValue([])
      let sessionCalls = 0
      mockFetchSessions.mockImplementation(async () => {
        sessionCalls += 1
        return [
          {
            id: 'thread-bbbb-2',
            createdAt: '2026-01-01T00:00:00Z',
            updatedAt: sessionCalls === 1 ? '2026-01-01T02:00:00Z' : '2026-01-01T02:00:05Z',
          },
        ]
      })
      renderChat()
      await vi.advanceTimersByTimeAsync(0)
      await openThreadB()

      await vi.advanceTimersByTimeAsync(5_000)

      expect(mockFetchDialogueHistory).not.toHaveBeenCalled()
    } finally {
      vi.useRealTimers()
    }
  })
})

describe('ChatPage inline question edit', () => {
  it('edits_inline_prunes_the_old_branch_and_runs_with_dialogue_node', async () => {
    // 树化会话：主线 n1（提问）→ a1（回答），历史已回放。
    const dialogueTree: DialogueTree = {
      threadId: 'thread-edit',
      nodes: [
        {
          nodeId: 'n1',
          parentId: '',
          kind: 'q',
          content: '第一个问题',
          runId: 'run-1',
          siblingOrder: 1,
          selected: true,
          createdAt: '2026-01-01T00:00:00Z',
        },
        {
          nodeId: 'a1',
          parentId: 'n1',
          kind: 'a',
          content: '',
          runId: 'run-1',
          siblingOrder: 1,
          selected: false,
          createdAt: '2026-01-01T00:01:00Z',
        },
      ],
      mainline: ['n1', 'a1'],
    }
    vi.mocked(fetchDialogueTree).mockResolvedValue(dialogueTree)
    vi.mocked(consumeDialogueHistory).mockImplementation(async (_threadId, handlers) => {
      handlers.onSnapshot([
        { kind: 'message', id: 'u-1', role: 'user', content: '第一个问题' },
        { kind: 'message', id: 'a-1', role: 'assistant', content: '第一答' },
      ] as never)
    })
    const stub = agentStub()
    mockCreateAgent.mockReturnValue(stub as never)
    const user = userEvent.setup()
    renderChat()

    await screen.findByText('第一答')
    await user.click(screen.getByRole('button', { name: '重编辑提问' }))

    // 行内编辑态：原气泡位置替换为编辑器，原文预填。
    const editor = screen.getByLabelText('编辑提问') as HTMLTextAreaElement
    expect(editor.value).toBe('第一个问题')
    await user.clear(editor)
    await user.type(editor, '修改后的问题')
    await user.click(screen.getByRole('button', { name: '发送编辑后的提问' }))

    await waitFor(() => expect(stub.runAgent).toHaveBeenCalledTimes(1))
    // 兄弟提问建在被编辑节点所在分叉组（editOf = n1），运行携带其 nodeId。
    expect(createDialogueQuestion).toHaveBeenCalledWith(expect.any(String), '修改后的问题', 'n1')
    expect(stub.runAgent.mock.calls[0][0]).toMatchObject({
      forwardedProps: { dialogue: { nodeId: 'node-test-1' } },
    })
    // 主线剪枝：被编辑提问之后的旧回答（第一答）退出视图，不出现新回答挂旧子树。
    const log = screen.getByRole('log')
    expect(log).toHaveTextContent('修改后的问题')
    expect(log).not.toHaveTextContent('第一答')
  })
})

describe('ChatPage taskrun return alignment', () => {
  // 主线三问场景：第二问（n2）有 2 个兄弟（n2b 为分支侧），第三问（n3）
  // 独苗无分叉。历史快照在第一答与第二问之间混入 taskrun 回送消息——
  // 提问导航 / 序号 / 重编辑对位主线提问节点时必须排除它，否则第二问会
  // 被对位到第三问的节点、第三问越界落空。

  function alignmentTree(): DialogueTree {
    return {
      threadId: 'thread-align',
      nodes: [
        { nodeId: 'n1', parentId: '', kind: 'q', content: '第一个问题', siblingOrder: 1, selected: true, createdAt: '2026-01-01T00:00:00Z' },
        { nodeId: 'a1', parentId: 'n1', kind: 'a', content: '', runId: 'run-1', siblingOrder: 1, selected: false, createdAt: '2026-01-01T00:01:00Z' },
        { nodeId: 'n2', parentId: 'a1', kind: 'q', content: '第二个问题', siblingOrder: 1, selected: true, createdAt: '2026-01-01T00:02:00Z' },
        { nodeId: 'n2b', parentId: 'a1', kind: 'q', content: '第二问的分支改写', siblingOrder: 2, selected: false, createdAt: '2026-01-01T00:03:00Z' },
        { nodeId: 'a2', parentId: 'n2', kind: 'a', content: '', runId: 'run-2', siblingOrder: 1, selected: false, createdAt: '2026-01-01T00:04:00Z' },
        { nodeId: 'n3', parentId: 'a2', kind: 'q', content: '第三个问题', siblingOrder: 1, selected: true, createdAt: '2026-01-01T00:05:00Z' },
        { nodeId: 'a3', parentId: 'n3', kind: 'a', content: '', runId: 'run-3', siblingOrder: 1, selected: false, createdAt: '2026-01-01T00:06:00Z' },
      ],
      mainline: ['n1', 'a1', 'n2', 'a2', 'n3', 'a3'],
    }
  }

  function alignmentSnapshot(): ChatItem[] {
    return [
      { kind: 'message', id: 'u-1', role: 'user', name: 'user', content: '第一个问题' },
      { kind: 'message', id: 'a-1', role: 'assistant', content: '第一答' },
      { kind: 'message', id: 't-1', role: 'user', name: 'taskrun', content: '[taskrun] Background task t-9 finished: completed.' },
      { kind: 'message', id: 'u-2', role: 'user', name: 'user', content: '第二个问题' },
      { kind: 'message', id: 'a-2', role: 'assistant', content: '第二答' },
      { kind: 'message', id: 'u-3', role: 'user', name: 'user', content: '第三个问题' },
      { kind: 'message', id: 'a-3', role: 'assistant', content: '第三答' },
    ]
  }

  async function mountAlignmentScene(snapshot: ChatItem[]) {
    vi.mocked(fetchDialogueTree).mockResolvedValue(alignmentTree())
    vi.mocked(consumeDialogueHistory).mockImplementation(async (_threadId, handlers) => {
      handlers.onSnapshot(snapshot as never)
    })
    renderChat()
    await screen.findByText('第三答')
  }

  function messageTurn(messageId: string): HTMLElement {
    return document.querySelector(`[data-message-id="${messageId}"]`) as HTMLElement
  }

  it('shows_the_fork_position_of_the_second_mainline_node_for_the_question_after_a_taskrun_return', async () => {
    const user = userEvent.setup()
    await mountAlignmentScene(alignmentSnapshot())

    // 导航点恰为真实提问数：回送消息不占位次。
    expect(screen.getAllByRole('button', { name: /跳转到提问/ })).toHaveLength(3)

    await user.hover(screen.getByRole('button', { name: '跳转到提问 2' }))
    const list = await screen.findByLabelText('提问列表')
    expect(within(list).getByRole('button', { name: '第二个问题' })).toBeInTheDocument()
    // 第二问对位主线第 2 个提问节点：取 n2 的分叉位次 1/2（顺移一位会
    // 落到独苗的第三问，无位次可显）。
    expect(within(list).getByText('1/2')).toBeInTheDocument()
    expect(within(list).queryByRole('button', { name: /taskrun/ })).not.toBeInTheDocument()

    // 消息工具位的分叉控件同源对位：第二问带 1/2，第三问独苗不带。
    expect(within(messageTurn('u-2')).getByLabelText('分支切换')).toHaveTextContent('1/2')
    expect(within(messageTurn('u-3')).queryByLabelText('分支切换')).toBeNull()
  })

  it('switches_the_question_after_a_taskrun_return_to_its_own_mainline_node', async () => {
    vi.mocked(switchDialogueMainline).mockResolvedValue(alignmentTree())
    const user = userEvent.setup()
    await mountAlignmentScene(alignmentSnapshot())

    await user.hover(screen.getByRole('button', { name: '跳转到提问 2' }))
    const list = await screen.findByLabelText('提问列表')
    await user.click(within(list).getByRole('button', { name: '下一分支' }))

    // 分支切换落在第二问自己的节点（n2），而非顺移后的其它节点。
    await waitFor(() =>
      expect(switchDialogueMainline).toHaveBeenCalledWith(expect.any(String), 'n2', 'right'),
    )
  })

  it('edits_the_question_after_a_taskrun_return_against_its_own_mainline_node', async () => {
    const stub = agentStub()
    mockCreateAgent.mockReturnValue(stub as never)
    const user = userEvent.setup()
    await mountAlignmentScene(alignmentSnapshot())

    await user.click(within(messageTurn('u-2')).getByRole('button', { name: '重编辑提问' }))
    const editor = screen.getByLabelText('编辑提问') as HTMLTextAreaElement
    expect(editor.value).toBe('第二个问题')
    await user.clear(editor)
    await user.type(editor, '修改后的第二问')
    await user.click(screen.getByRole('button', { name: '发送编辑后的提问' }))

    // 重编辑的兄弟提问建在第二问自己的节点（n2）：对位错一位会落到 n3
    // 或越界返回。
    await waitFor(() =>
      expect(createDialogueQuestion).toHaveBeenCalledWith(expect.any(String), '修改后的第二问', 'n2'),
    )
    expect(stub.runAgent).toHaveBeenCalledTimes(1)
  })

  it('keeps_question_alignment_unchanged_without_a_taskrun_return', async () => {
    const user = userEvent.setup()
    await mountAlignmentScene(alignmentSnapshot().filter((item) => item.kind !== 'message' || item.id !== 't-1'))

    expect(screen.getAllByRole('button', { name: /跳转到提问/ })).toHaveLength(3)
    await user.hover(screen.getByRole('button', { name: '跳转到提问 2' }))
    const list = await screen.findByLabelText('提问列表')
    expect(within(list).getByText('1/2')).toBeInTheDocument()
    expect(within(messageTurn('u-2')).getByLabelText('分支切换')).toHaveTextContent('1/2')
  })
})
