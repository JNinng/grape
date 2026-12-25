import { beforeEach, describe, expect, it, vi } from 'vitest'
import {
  consumeDialogueHistory,
  fetchDialogueHistory,
  forkGroupOf,
  mainlineQuestions,
  type DialogueTree,
} from './dialogue'
import { authFetch } from '../api/http'
import type { ChatItem } from './events'

// 对话树投影助手与主线快照跟流消费的纯逻辑单测：主线提问序与分叉组兄
// 弟序是重编辑映射与 ‹ i/n › 控件的基准，错位即编辑错节点、切换错方向；
// 跟流消费的合成锚点剔除、重复快照跳过、signal 中止与在途运行
// RUN_STARTED 放行及事件转发是刷新恢复渲染的正确性前提。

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

// chunkedResponse 构造按给定字节分片依次投递的 POST /dialogue/history 响
// 应（消费端只读 ok 与 body）：分片用于验证跨 chunk 的 SSE 分帧解析。
function chunkedResponse(chunks: Uint8Array[]): Awaited<ReturnType<typeof authFetch>> {
  return {
    ok: true,
    body: new ReadableStream<Uint8Array>({
      start(controller) {
        for (const chunk of chunks) {
          controller.enqueue(chunk)
        }
        controller.close()
      },
    }),
  } as Awaited<ReturnType<typeof authFetch>>
}

// sseResponse 构造单分片投递的最小响应形状。
function sseResponse(body: string): Awaited<ReturnType<typeof authFetch>> {
  return chunkedResponse([new TextEncoder().encode(body)])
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
  it('snapshots_then_replays_the_inflight_run_from_its_real_run_started', async () => {
    mockAuthFetch.mockResolvedValue(sseResponse(sse([
      '{"type":"RUN_STARTED","threadId":"t","runId":"dialogue-history"}',
      '{"type":"MESSAGES_SNAPSHOT","messages":[{"id":"u1","role":"user","content":"q"}],"rawEvent":{"messages":{"u1":{"timestamp":1000}}}}',
      '{"type":"RUN_STARTED","threadId":"t","runId":"run-real"}',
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
    // 合成锚点剔除；在途运行的真实 RUN_STARTED（整轮重放开端）与真实终
    // 态（RUN_ERROR）放行交调用方收敛 running 态。
    expect(events.map((event) => event.type)).toEqual([
      'RUN_STARTED',
      'TEXT_MESSAGE_START',
      'TEXT_MESSAGE_CONTENT',
      'RUN_ERROR',
    ])
  })

  it('skips_only_the_synthetic_anchors_and_resolves_without_events_when_no_run_is_inflight', async () => {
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
    // 无在途运行：合成 RUN_STARTED 与合成 RUN_FINISHED 均剔除，无事件转发。
    expect(events).toHaveLength(0)
  })

  it('sends_follow_true_in_the_request_body', async () => {
    mockAuthFetch.mockResolvedValue(sseResponse(sse([
      '{"type":"RUN_STARTED","threadId":"t","runId":"dialogue-history"}',
      '{"type":"MESSAGES_SNAPSHOT","messages":[]}',
      '{"type":"RUN_FINISHED","threadId":"t","runId":"dialogue-history"}',
    ])))
    await consumeDialogueHistory('t', { onSnapshot: () => {}, onEvent: () => {} })
    expect(mockAuthFetch).toHaveBeenCalledTimes(1)
    const [url, init] = mockAuthFetch.mock.calls[0]
    expect(url).toBe('/agui/dialogue/history')
    expect(JSON.parse(String(init?.body))).toEqual({ threadId: 't', follow: true })
  })

  it('fetchDialogueHistory_sends_thread_id_only_for_a_one_shot_snapshot', async () => {
    mockAuthFetch.mockResolvedValue(sseResponse(sse([
      '{"type":"RUN_STARTED","threadId":"t","runId":"dialogue-history"}',
      '{"type":"MESSAGES_SNAPSHOT","messages":[]}',
      '{"type":"RUN_FINISHED","threadId":"t","runId":"dialogue-history"}',
    ])))
    await fetchDialogueHistory('t')
    const [url, init] = mockAuthFetch.mock.calls[0]
    expect(url).toBe('/agui/dialogue/history')
    expect(JSON.parse(String(init?.body))).toEqual({ threadId: 't' })
  })

  it('ignores_ping_comment_lines_between_events', async () => {
    const body = [
      'data: {"type":"RUN_STARTED","threadId":"t","runId":"dialogue-history"}',
      '',
      ': ping',
      '',
      'data: {"type":"MESSAGES_SNAPSHOT","messages":[]}',
      '',
      ': ping',
      '',
      'data: {"type":"TEXT_MESSAGE_CONTENT","messageId":"m1","delta":"partial"}',
      '',
    ].join('\n')
    mockAuthFetch.mockResolvedValue(sseResponse(body))
    const snapshots: number[] = []
    const events: { type: string }[] = []
    await consumeDialogueHistory('t', {
      onSnapshot: () => snapshots.push(1),
      onEvent: (event) => events.push({ type: event.type }),
    })
    // 注释行不带 data 载荷：不产生事件，前后事件照常解析。
    expect(snapshots).toEqual([1])
    expect(events).toEqual([{ type: 'TEXT_MESSAGE_CONTENT' }])
  })

  it('reassembles_events_split_across_chunks_including_multibyte_bytes', async () => {
    const encoder = new TextEncoder()
    const snapshotLine = 'data: {"type":"MESSAGES_SNAPSHOT","messages":[]}\n\n'
    const contentBytes = encoder.encode(
      'data: {"type":"TEXT_MESSAGE_CONTENT","messageId":"m1","delta":"你好"}\n\n',
    )
    // 切点落在多字节字符「好」的 UTF-8 字节序列内部：分帧缓冲按 \n 拼
    // 接跨 chunk 的行，stream 解码按字节拼接跨 chunk 的字符。
    const cut = encoder.encode(
      'data: {"type":"TEXT_MESSAGE_CONTENT","messageId":"m1","delta":"你',
    ).length + 1
    mockAuthFetch.mockResolvedValue(chunkedResponse([
      encoder.encode(
        'data: {"type":"RUN_STARTED","threadId":"t","runId":"dialogue-history"}\n\n' + snapshotLine.slice(0, 20),
      ),
      encoder.encode(snapshotLine.slice(20)),
      contentBytes.slice(0, cut),
      contentBytes.slice(cut),
      encoder.encode('data: {"type":"RUN_FINISHED","threadId":"t","runId":"run-real"}\n\n'),
    ]))
    const snapshots: number[] = []
    const events: string[] = []
    const deltas: string[] = []
    await consumeDialogueHistory('t', {
      onSnapshot: () => snapshots.push(1),
      onEvent: (event) => {
        events.push(event.type)
        if (event.type === 'TEXT_MESSAGE_CONTENT') {
          deltas.push(event.delta)
        }
      },
    })
    expect(snapshots).toEqual([1])
    expect(events).toEqual(['TEXT_MESSAGE_CONTENT', 'RUN_FINISHED'])
    expect(deltas).toEqual(['你好'])
  })

  it('forwards_only_the_first_snapshot_and_skips_the_repeated_one', async () => {
    mockAuthFetch.mockResolvedValue(sseResponse(sse([
      '{"type":"MESSAGES_SNAPSHOT","messages":[{"id":"u1","role":"user","content":"q"}]}',
      '{"type":"MESSAGES_SNAPSHOT","messages":[{"id":"u1","role":"user","content":"q"},{"id":"a1","role":"assistant","content":"answer"}]}',
      '{"type":"TEXT_MESSAGE_CONTENT","messageId":"m1","delta":"partial"}',
    ])))
    const snapshots: ChatItem[][] = []
    const events: string[] = []
    await consumeDialogueHistory('t', {
      onSnapshot: (items) => snapshots.push(items),
      onEvent: (event) => events.push(event.type),
    })
    // 只回调首个快照；其后重复的 MESSAGES_SNAPSHOT 整体跳过（既不再回调
    // onSnapshot，也不转发给 onEvent），其后其他事件照常回调。
    expect(snapshots).toEqual([[{ kind: 'message', id: 'u1', role: 'user', content: 'q' }]])
    expect(events).toEqual(['TEXT_MESSAGE_CONTENT'])
  })

  it('stops_reading_and_resolves_without_further_callbacks_when_the_signal_aborts', async () => {
    // 首分片由测试显式投递；signal 取消时模拟传输层随客户端断开而结束
    // 响应体（真实 fetch 里 signal 取消即拆流），未处理的后续分片不再解析。
    const controller = new AbortController()
    let deliverFirst: () => void = () => {}
    let closeBody: () => void = () => {}
    const body = new ReadableStream<Uint8Array>({
      start(streamController) {
        deliverFirst = () => {
          streamController.enqueue(new TextEncoder().encode(sse([
            '{"type":"MESSAGES_SNAPSHOT","messages":[{"id":"u1","role":"user","content":"q"}]}',
            '{"type":"TEXT_MESSAGE_START","messageId":"m1","role":"assistant"}',
          ])))
        }
        closeBody = () => streamController.close()
      },
    })
    mockAuthFetch.mockImplementation(async (_path, init) => {
      init?.signal?.addEventListener('abort', () => closeBody())
      return { ok: true, body } as Awaited<ReturnType<typeof authFetch>>
    })

    const snapshots: ChatItem[][] = []
    const events: string[] = []
    const consumed = consumeDialogueHistory(
      't',
      {
        onSnapshot: (items) => snapshots.push(items),
        onEvent: (event) => events.push(event.type),
      },
      controller.signal,
    )
    // signal 随请求转发给传输层，中止才能到达读取侧。
    expect(mockAuthFetch.mock.calls[0]?.[1]?.signal).toBe(controller.signal)

    deliverFirst()
    await new Promise<void>((resolve) => { setTimeout(resolve, 0) })
    expect(snapshots).toEqual([[{ kind: 'message', id: 'u1', role: 'user', content: 'q' }]])
    expect(events).toEqual(['TEXT_MESSAGE_START'])

    controller.abort()
    await expect(consumed).resolves.toBeUndefined()
    // 中止后读取停止：Promise 正常 resolve，不再回调 onSnapshot / onEvent。
    expect(snapshots).toEqual([[{ kind: 'message', id: 'u1', role: 'user', content: 'q' }]])
    expect(events).toEqual(['TEXT_MESSAGE_START'])
  })
})
