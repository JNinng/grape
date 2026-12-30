import { cleanup, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ChatItem } from '../../agui/events'
import { QuestionNavigator, userQuestionsOf } from './QuestionNavigator'

afterEach(cleanup)

function historyItems(): ChatItem[] {
  return [
    { kind: 'message', id: 'u-1', role: 'user', content: '第一个问题' },
    { kind: 'message', id: 'a-1', role: 'assistant', content: '回答' },
    { kind: 'message', id: 'u-2', role: 'user', content: '第二个问题' },
  ]
}

describe('userQuestionsOf', () => {
  it('extracts_only_user_messages_in_stream_order', () => {
    expect(userQuestionsOf(historyItems())).toEqual([
      { id: 'u-1', text: '第一个问题' },
      { id: 'u-2', text: '第二个问题' },
    ])
  })

  it('drops_empty_user_messages', () => {
    const items: ChatItem[] = [{ kind: 'message', id: 'u-0', role: 'user', content: '' }]
    expect(userQuestionsOf(items)).toEqual([])
  })

  it('attaches_fork_position_from_the_callback', () => {
    const questions = userQuestionsOf(historyItems(), (id) =>
      id === 'u-2' ? { index: 0, count: 2 } : undefined,
    )
    expect(questions[0].fork).toBeUndefined()
    expect(questions[1].fork).toEqual({ index: 0, count: 2 })
  })

  // 任务结果回送不是提问：混在消息流里不得生成节点，也不得后移后续提问
  // 的位次（对位主线提问节点的基准序）。
  it('skips_taskrun_returns_so_later_questions_keep_their_positions', () => {
    const items: ChatItem[] = [
      { kind: 'message', id: 'u-1', role: 'user', name: 'user', content: '第一个问题' },
      { kind: 'message', id: 'a-1', role: 'assistant', content: '回答' },
      {
        kind: 'message',
        id: 't-1',
        role: 'user',
        name: 'taskrun',
        content: '[taskrun] Background task t-9 finished: completed.',
      },
      { kind: 'message', id: 'u-2', role: 'user', name: 'user', content: '第二个问题' },
    ]
    const forkCalls: string[] = []
    const questions = userQuestionsOf(items, (id) => {
      forkCalls.push(id)
      return { index: 0, count: 3 }
    })

    expect(questions.map((question) => question.id)).toEqual(['u-1', 'u-2'])
    // 位次回调只对真实提问发起：回送消息不进入对位序列。
    expect(forkCalls).toEqual(['u-1', 'u-2'])
  })

  it('keeps_the_stream_order_when_no_taskrun_return_exists', () => {
    expect(userQuestionsOf(historyItems()).map((question) => question.id)).toEqual(['u-1', 'u-2'])
  })
})

describe('QuestionNavigator', () => {
  it('renders_nothing_without_user_questions', () => {
    const { container } = render(
      <QuestionNavigator
        items={[{ kind: 'message', id: 'a-1', role: 'assistant', content: '回答' }]}
        onJump={vi.fn()}
      />,
    )

    expect(container).toBeEmptyDOMElement()
  })

  it('renders_one_dot_per_question', () => {
    render(<QuestionNavigator items={historyItems()} onJump={vi.fn()} />)

    expect(screen.getAllByRole('button', { name: /跳转到提问/ })).toHaveLength(2)
  })

  it('renders_no_dot_for_a_taskrun_return_in_the_stream', () => {
    const items: ChatItem[] = [
      { kind: 'message', id: 'u-1', role: 'user', content: '第一个问题' },
      {
        kind: 'message',
        id: 't-1',
        role: 'user',
        name: 'taskrun',
        content: '[taskrun] Background task t-9 finished: completed.',
      },
    ]
    render(<QuestionNavigator items={items} onJump={vi.fn()} />)

    // 只有真实提问成点：回送消息不占导航位次。
    expect(screen.getAllByRole('button', { name: /跳转到提问/ })).toHaveLength(1)
    expect(screen.queryByRole('button', { name: /taskrun/ })).not.toBeInTheDocument()
  })

  it('lists_questions_on_hover_and_jumps_from_a_row', async () => {
    const user = userEvent.setup()
    const onJump = vi.fn()
    render(<QuestionNavigator items={historyItems()} onJump={onJump} />)

    await user.hover(screen.getByRole('button', { name: '跳转到提问 1' }))
    await user.click(await screen.findByRole('button', { name: '第二个问题' }))

    expect(onJump).toHaveBeenCalledWith('u-2')
    expect(screen.queryByRole('button', { name: '第二个问题' })).not.toBeInTheDocument()
  })

  it('shows_full_question_text_on_row_hover', async () => {
    const user = userEvent.setup()
    render(<QuestionNavigator items={historyItems()} onJump={vi.fn()} />)

    await user.hover(screen.getByRole('button', { name: '跳转到提问 1' }))
    expect(await screen.findByRole('button', { name: '第一个问题' })).toHaveAttribute(
      'title',
      '第一个问题',
    )
  })

  it('jumps_from_a_dot', async () => {
    const user = userEvent.setup()
    const onJump = vi.fn()
    render(<QuestionNavigator items={historyItems()} onJump={onJump} />)

    await user.click(screen.getByRole('button', { name: '跳转到提问 2' }))

    expect(onJump).toHaveBeenCalledWith('u-2')
  })

  it('shows_fork_position_in_the_question_list_rows', async () => {
    const user = userEvent.setup()
    render(
      <QuestionNavigator
        items={historyItems()}
        onJump={vi.fn()}
        forkOf={(id) => (id === 'u-1' ? { index: 1, count: 3 } : undefined)}
      />,
    )

    await user.hover(screen.getByRole('button', { name: '跳转到提问 1' }))
    expect(await screen.findByText('2/3')).toBeInTheDocument()
    // 行的可访问名称仍是提问原文（位次徽标 aria-hidden），点击照常跳转。
    await user.click(screen.getByRole('button', { name: '第一个问题' }))
  })

  it('switches_branches_inline_when_onForkSwitch_is_provided', async () => {
    const user = userEvent.setup()
    const onForkSwitch = vi.fn()
    const onJump = vi.fn()
    render(
      <QuestionNavigator
        items={historyItems()}
        onJump={onJump}
        forkOf={(id) => (id === 'u-1' ? { index: 0, count: 2 } : undefined)}
        onForkSwitch={onForkSwitch}
      />,
    )

    await user.hover(screen.getByRole('button', { name: '跳转到提问 1' }))
    const prev = await screen.findByRole('button', { name: '上一分支' })
    const next = screen.getByRole('button', { name: '下一分支' })
    // 出界侧禁用；另一侧点击即切换，且不触发行跳转。
    expect(prev).toBeDisabled()
    await user.click(next)
    expect(onForkSwitch).toHaveBeenCalledWith('u-1', 'right')
    expect(onJump).not.toHaveBeenCalled()
  })

  it('does_not_render_switch_controls_without_onForkSwitch', async () => {
    const user = userEvent.setup()
    render(
      <QuestionNavigator
        items={historyItems()}
        onJump={vi.fn()}
        forkOf={(id) => (id === 'u-1' ? { index: 1, count: 3 } : undefined)}
      />,
    )

    await user.hover(screen.getByRole('button', { name: '跳转到提问 1' }))
    expect(await screen.findByText('2/3')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '上一分支' })).not.toBeInTheDocument()
  })
})
