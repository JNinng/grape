import { beforeEach, describe, expect, it, vi } from 'vitest'
import { consumeDialogueHistory, forkGroupOf, mainlineQuestions, type DialogueTree } from './dialogue'
import { authFetch } from '../api/http'

// 对话树投影助手与主线快照跟流消费的纯逻辑单测：主线提问序与分叉组兄
// 弟序是重编辑映射与 ‹ i/n › 控件的基准，错位即编辑错节点、切换错方向；
// 跟流消费的合成锚点剔除与事件转发是刷新恢复渲染的正确性前提。

function treeWith(nodes: DialogueTree['nodes'], mainline: string[]): DialogueTree {
  return { threadId: 't', nodes, mainline }
}

vi.mock('../api/http', () => ({
  authFetch: vi.fn(),
}))

const mockAuthFetch = vi.mocked(authFetch)

beforeEach(() => {
  mockAuthFetch.mockReset()
})

// sseResponse 构造 POST /dialogue/history 的最小响应形状（消费端只读
// ok 与 body）。
function sseResponse(body: string): Awaited<ReturnType<typeof authFetch>> {
  const encoder = new TextEncoder()
  return {
    ok: true,
    body: new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(encoder.encode(body))
        controller.close()
      },
    }),
  } as Awaited<ReturnType<typeof authFetch>>
}

function sse(events: string[]): string {
  return events.map((event) => `data: ${event}\n\n`).join('')
}

describe('dialogue tree projection', () => {
  it('mainlineQuestions_returns_question_nodes_in_mainline_order', () => {
    const tree = treeWith(
      [
        { nodeId: 'a1', parentId: 'n1', kind: 'a', content: '', siblingOrder: 1, selected: false, createdAt: '' },
        { nodeId: 'n2', parentId: 'a1', kind: 'q', content: 'second', siblingOrder: 1, selected: true, createdAt: '' },
        { nodeId: 'n1', parentId: '', kind: 'q', content: 'first', siblingOrder: 1, selected: true, createdAt: '' },
      ],
      ['n1', 'a1', 'n2'],
    )
    expect(mainlineQuestions(tree).map((node) => node.nodeId)).toEqual(['n1', 'n2'])
  })

  it('forkGroupOf_sorts_siblings_by_order_within_the_group', () => {
    const tree = treeWith(
      [
        { nodeId: 'b', parentId: '', kind: 'q', content: 'b', siblingOrder: 2, selected: false, createdAt: '' },
        { nodeId: 'a', parentId: '', kind: 'q', content: 'a', siblingOrder: 1, selected: true, createdAt: '' },
        { nodeId: 'c', parentId: 'a', kind: 'q', content: 'c', siblingOrder: 1, selected: false, createdAt: '' },
      ],
      ['a'],
    )
    expect(forkGroupOf(tree, '').map((node) => node.nodeId)).toEqual(['a', 'b'])
    expect(forkGroupOf(tree, 'a').map((node) => node.nodeId)).toEqual(['c'])
  })
})

describe('consumeDialogueHistory', () => {
  it('snapshots_first_then_forwards_follow_events_skipping_synthetic_anchors', async () => {
    mockAuthFetch.mockResolvedValue(sseResponse(sse([
      '{"type":"RUN_STARTED","threadId":"t","runId":"dialogue-history"}',
      '{"type":"MESSAGES_SNAPSHOT","messages":[{"id":"u1","role":"user","content":"q"}],"rawEvent":{"messages":{"u1":{"timestamp":1000}}}}',
      '{"type":"RUN_FINISHED","threadId":"t","runId":"dialogue-history"}',
      '{"type":"TEXT_MESSAGE_START","messageId":"m1","role":"assistant"}',
      '{"type":"TEXT_MESSAGE_CONTENT","messageId":"m1","delta":"partial"}',
      '{"type":"RUN_ERROR","threadId":"t","message":"boom"}',
    ])))
    const snapshot: unknown[] = []
    const events: { type: string }[] = []
    await consumeDialogueHistory('t', {
      onSnapshot: (items) => snapshot.push(...items),
      onEvent: (event) => events.push({ type: event.type }),
    })
    // 快照即回调（折叠为渲染项并回填起始时间）。
    expect(snapshot).toHaveLength(1)
    expect(snapshot[0]).toMatchObject({ kind: 'message', role: 'user', content: 'q', startedAt: 1000 })
    // 合成运行的锚点（RUN_STARTED 与 dialogue-history 的 RUN_FINISHED）剔
    // 除；在途运行的真实终态（RUN_ERROR）放行交调用方收敛。
    expect(events.map((event) => event.type)).toEqual([
      'TEXT_MESSAGE_START',
      'TEXT_MESSAGE_CONTENT',
      'RUN_ERROR',
    ])
  })

  it('resolves_after_snapshot_only_stream', async () => {
    mockAuthFetch.mockResolvedValue(sseResponse(sse([
      '{"type":"RUN_STARTED","threadId":"t","runId":"dialogue-history"}',
      '{"type":"MESSAGES_SNAPSHOT","messages":[]}',
      '{"type":"RUN_FINISHED","threadId":"t","runId":"dialogue-history"}',
    ])))
    const events: unknown[] = []
    await consumeDialogueHistory('t', {
      onSnapshot: () => {},
      onEvent: (event) => events.push(event),
    })
    expect(events).toHaveLength(0)
  })
})
