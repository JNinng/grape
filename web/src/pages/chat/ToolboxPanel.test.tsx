import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { fetchToolboxes, resetToolbox, setToolboxEnabled } from '../../api/sessionTools'
import { loadToolboxOverrides } from '../../agui/toolboxPrefs'
import { ToolboxPanel } from './ToolboxPanel'

vi.mock('../../api/sessionTools', () => ({
  fetchToolboxes: vi.fn(),
  setToolboxEnabled: vi.fn(),
  resetToolbox: vi.fn(),
}))

const mockFetchToolboxes = vi.mocked(fetchToolboxes)
const mockSetEnabled = vi.mocked(setToolboxEnabled)
const mockReset = vi.mocked(resetToolbox)

const knowledgeToolbox = {
  name: 'knowledge',
  description: 'internal knowledge base: search docs / list libraries',
  userEnabled: null,
}

beforeEach(() => {
  localStorage.clear()
  mockFetchToolboxes.mockResolvedValue([knowledgeToolbox])
  mockSetEnabled.mockResolvedValue(undefined)
  mockReset.mockResolvedValue(undefined)
})

afterEach(() => {
  cleanup()
  vi.resetAllMocks()
})

async function openPanel(user: ReturnType<typeof userEvent.setup>, props = {}) {
  render(<ToolboxPanel threadId="thread-1" {...props} />)
  // 点击触发器打开浮层；面板以 dialog 角色出现（加载失败用例不渲染
  // 工具箱条目，不能等条目文本）。
  await user.click(screen.getByRole('button', { name: '会话工具' }))
  await screen.findByRole('dialog', { name: '会话工具' })
}

describe('ToolboxPanel rendering', () => {
  it('loads_and_renders_user_level_states_with_the_effective_value', async () => {
    const user = userEvent.setup()
    await openPanel(user)

    expect(mockFetchToolboxes).toHaveBeenCalledWith()
    expect(screen.getByText('生效：启用')).toBeInTheDocument()
    // 两级开关以可访问名区分；均未设置时「清除」动作不出现。
    expect(screen.getByRole('switch', { name: 'knowledge 本会话覆盖' })).toBeChecked()
    expect(screen.getByRole('switch', { name: 'knowledge 用户默认' })).toBeChecked()
    expect(screen.queryByRole('button', { name: '清除 knowledge 的会话覆盖' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '清除 knowledge 的用户默认' })).not.toBeInTheDocument()
  })

  it('merges_the_local_session_override_over_the_user_default', async () => {
    const user = userEvent.setup()
    localStorage.setItem('grape.toolbox.thread-1', JSON.stringify({ knowledge: false }))
    mockFetchToolboxes.mockResolvedValue([{ ...knowledgeToolbox, userEnabled: true }])
    await openPanel(user)

    expect(screen.getByText('生效：停用')).toBeInTheDocument()
    expect(screen.getByRole('switch', { name: 'knowledge 本会话覆盖' })).not.toBeChecked()
    expect(screen.getByRole('switch', { name: 'knowledge 用户默认' })).toBeChecked()
    expect(screen.getByRole('button', { name: '清除 knowledge 的会话覆盖' })).toBeInTheDocument()
  })

  it('shows_an_error_message_when_loading_fails', async () => {
    const user = userEvent.setup()
    mockFetchToolboxes.mockRejectedValue(new Error('backend down'))
    await openPanel(user)

    expect(screen.getByRole('alert')).toHaveTextContent('backend down')
  })

  it('reloads_the_local_overrides_when_the_thread_changes', async () => {
    const user = userEvent.setup()
    const view = render(<ToolboxPanel threadId="thread-1" />)
    await user.click(screen.getByRole('button', { name: '会话工具' }))
    await screen.findByText('internal knowledge base: search docs / list libraries')

    // 上一会话有本地覆盖，新会话没有：换 threadId 即按新会话覆盖呈现。
    localStorage.setItem('grape.toolbox.thread-1', JSON.stringify({ knowledge: false }))
    localStorage.setItem('grape.toolbox.thread-2', JSON.stringify({ knowledge: true }))
    mockFetchToolboxes.mockResolvedValue([{ ...knowledgeToolbox, userEnabled: false }])
    view.rerender(<ToolboxPanel threadId="thread-2" />)

    await waitFor(() => expect(screen.getByText('生效：启用')).toBeInTheDocument())
  })
})

describe('ToolboxPanel session override', () => {
  it('writes_the_override_locally_without_a_backend_call', async () => {
    const user = userEvent.setup()
    await openPanel(user)

    await user.click(screen.getByRole('switch', { name: 'knowledge 本会话覆盖' }))

    // 本地生效：立即呈现停用并持久化到 localStorage（forwardedProps 源）。
    expect(screen.getByText('生效：停用')).toBeInTheDocument()
    expect(loadToolboxOverrides('thread-1')).toEqual({ knowledge: false })
    expect(mockSetEnabled).not.toHaveBeenCalled()
  })

  it('clears_the_override_back_to_the_user_default', async () => {
    const user = userEvent.setup()
    localStorage.setItem('grape.toolbox.thread-1', JSON.stringify({ knowledge: false }))
    mockFetchToolboxes.mockResolvedValue([{ ...knowledgeToolbox, userEnabled: true }])
    await openPanel(user)

    await user.click(screen.getByRole('button', { name: '清除 knowledge 的会话覆盖' }))

    // 回落用户默认（启用），本地条目移除。
    expect(screen.getByText('生效：启用')).toBeInTheDocument()
    expect(loadToolboxOverrides('thread-1')).toEqual({})
    expect(mockReset).not.toHaveBeenCalled()
  })
})

describe('ToolboxPanel user default', () => {
  it('writes_the_user_level_switch_to_the_backend', async () => {
    const user = userEvent.setup()
    await openPanel(user)

    await user.click(screen.getByRole('switch', { name: 'knowledge 用户默认' }))

    await waitFor(() => expect(mockSetEnabled).toHaveBeenCalledWith({ toolbox: 'knowledge', enabled: false }))
  })

  it('rolls_back_the_optimistic_update_when_the_write_fails', async () => {
    const user = userEvent.setup()
    mockSetEnabled.mockRejectedValue(new Error('write failed'))
    await openPanel(user)

    await user.click(screen.getByRole('switch', { name: 'knowledge 用户默认' }))

    // 回滚到后端用户级值（未设置 = 启用）并提示错误。
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('write failed'))
    await waitFor(() => expect(screen.getByText('生效：启用')).toBeInTheDocument())
  })

  it('resets_the_user_default_back_to_the_builtin_default', async () => {
    const user = userEvent.setup()
    mockFetchToolboxes.mockResolvedValue([{ ...knowledgeToolbox, userEnabled: false }])
    await openPanel(user)

    await user.click(screen.getByRole('button', { name: '清除 knowledge 的用户默认' }))

    await waitFor(() => expect(mockReset).toHaveBeenCalledWith({ toolbox: 'knowledge' }))
    await waitFor(() => expect(screen.getByText('生效：启用')).toBeInTheDocument())
  })
})

describe('ToolboxPanel availability', () => {
  it('disables_the_trigger_while_a_run_is_in_flight', async () => {
    const user = userEvent.setup()
    render(<ToolboxPanel threadId="thread-1" disabled />)
    expect(screen.getByRole('button', { name: '会话工具' })).toBeDisabled()
    await user.click(screen.getByRole('button', { name: '会话工具' }))
    expect(screen.queryByRole('dialog', { name: '会话工具' })).not.toBeInTheDocument()
  })

  it('toggles_the_panel_on_trigger_click', async () => {
    const user = userEvent.setup()
    render(<ToolboxPanel threadId="thread-1" />)
    const trigger = screen.getByRole('button', { name: '会话工具' })

    await user.click(trigger)
    await screen.findByRole('dialog', { name: '会话工具' })
    await user.click(trigger)

    expect(screen.queryByRole('dialog', { name: '会话工具' })).not.toBeInTheDocument()
  })
})
