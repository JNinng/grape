import type { ChatItem } from './events'
import { messagesToItems } from './events'
import { collectSnapshotMessages } from './history'
import { authFetch } from '../api/http'
import { toApiError } from '../api/toApiError'
import type { Event } from '@ag-ui/client'

// 对话树（可重编辑提问）端点封装：树数据、提问创建、回答提交、主线
// 切换与主线过滤快照（SSE，形状对齐 /agui/history，解析复用既有快照
// 管线）。所有请求只携带业务参数，归属由服务端认证身份决定。

// DialogueNodeDTO 是树节点投影：parentId 为空串即根节点；runId 仅回答
// 节点有值（运行启动时由服务端锚定落库，主线快照按运行边界过滤的关联
// 键）。
export interface DialogueNodeDTO {
  nodeId: string
  parentId: string
  kind: 'q' | 'a'
  content: string
  runId?: string
  siblingOrder: number
  selected: boolean
  createdAt: string
}

// DialogueTree 是整树投影：mainline 为主线 nodeId 序列（根→叶）。
export interface DialogueTree {
  threadId: string
  nodes: DialogueNodeDTO[]
  mainline: string[]
}

// DialogueThreadMeta 是侧栏对话树元数据；name 为空串即存量无业务名
// （展示层回退短 ID）。
export interface DialogueThreadMeta {
  id: string
  name?: string
  createdAt: string
  updatedAt: string
}

const dialogueBase = '/agui/dialogue'

// fetchDialogueThreads 按本人列对话树元数据（会话侧栏）。
export async function fetchDialogueThreads(): Promise<DialogueThreadMeta[]> {
  const res = await authFetch(`${dialogueBase}/threads`)
  if (!res.ok) {
    throw await toApiError(res)
  }
  const body = (await res.json()) as { threads?: DialogueThreadMeta[] }
  return body.threads ?? []
}

// fetchDialogueTree 取整树投影。未知会话返回空树（nodes 为空数组），
// 调用方以 nodes.length 判定存量无树会话。
export async function fetchDialogueTree(threadId: string): Promise<DialogueTree> {
  const res = await authFetch(`${dialogueBase}?threadId=${encodeURIComponent(threadId)}`)
  if (!res.ok) {
    throw await toApiError(res)
  }
  const body = (await res.json()) as DialogueTree
  return { threadId: body.threadId ?? threadId, nodes: body.nodes ?? [], mainline: body.mainline ?? [] }
}

// createDialogueQuestion 创建提问节点：editOf 非空即重编辑（在对应分叉
// 组内生成兄弟并接管主线选择），空即普通继续。返回 nodeId 供本次运行以
// forwardedProps.dialogue 下发。
export async function createDialogueQuestion(
  threadId: string,
  content: string,
  editOf?: string,
): Promise<{ nodeId: string }> {
  const res = await authFetch(`${dialogueBase}/question`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ threadId, content, editOf }),
  })
  if (!res.ok) {
    throw await toApiError(res)
  }
  const body = (await res.json()) as { nodeId?: string }
  if (!body.nodeId) {
    throw new Error('question failed: missing nodeId')
  }
  return { nodeId: body.nodeId }
}

// switchDialogueMainline 在同分叉组内移动主线选择（左右各一格），返回
// 切换后的整树投影。不重跑模型，视图重投影由调用方完成。
export async function switchDialogueMainline(
  threadId: string,
  nodeId: string,
  direction: 'left' | 'right',
): Promise<DialogueTree> {
  const res = await authFetch(`${dialogueBase}/switch`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ threadId, nodeId, direction }),
  })
  if (!res.ok) {
    throw await toApiError(res)
  }
  const body = (await res.json()) as DialogueTree
  return { threadId: body.threadId ?? threadId, nodes: body.nodes ?? [], mainline: body.mainline ?? [] }
}

// renameDialogueThread 显式改会话名（trim 与长度校验由服务端执行）：
// 存量无业务名的会话返回 404，调用方按不可改名处理。
export async function renameDialogueThread(threadId: string, name: string): Promise<void> {
  const res = await authFetch(`${dialogueBase}/rename`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ threadId, name }),
  })
  if (!res.ok) {
    throw await toApiError(res)
  }
}

// fetchDialogueHistory 拉取主线过滤快照并折叠为渲染项：POST SSE（请求体
// 不带 follow，服务端按一次性快照处理，快照后随即关流），解析复用
// /agui/history 的快照管线（首个 MESSAGES_SNAPSHOT 即回放并取消读取）。
// 仅做一次性快照投影（分叉切换、收敛轮询用）；带跟流的恢复消费见
// consumeDialogueHistory。
export async function fetchDialogueHistory(threadId: string): Promise<ChatItem[]> {
  const res = await authFetch(`${dialogueBase}/history`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ threadId }),
  })
  if (!res.ok) {
    throw await toApiError(res)
  }
  if (res.body === null) {
    return []
  }
  const snapshot = await collectSnapshotMessages(res.body)
  return messagesToItems(snapshot.messages, snapshot.source)
}

// DialogueHistoryStreamHandlers 是跟流消费的回调组：onSnapshot 收到首个
// MESSAGES_SNAPSHOT（折叠为渲染项，历史立即呈现）；onEvent 收到其后服务
// 端下发的事件（有在途运行时为该运行自起点起的整轮重放，含终态）。
export interface DialogueHistoryStreamHandlers {
  onSnapshot: (items: ChatItem[]) => void
  onEvent: (event: Event) => void
}

// snapshotRunID 是服务端主线过滤快照的合成运行 ID：其锚点事件
// （RUN_STARTED/RUN_FINISHED）不是在途运行的真实事件，消费端跳过；真实
// runId 的同类事件（跟流恢复时在途运行的整轮重放）原样放行。
const snapshotRunID = 'dialogue-history'

// consumeDialogueHistory 以 follow=true 拉取主线过滤快照并跟流恢复：首个
// MESSAGES_SNAPSHOT 即回调 onSnapshot（不等流关闭）。有在途运行时服务端
// 在快照后下发真实 RUN_STARTED，并自该运行起点整轮重放事件直到真实终态，
// 逐条回调 onEvent（快照只含已收口轮次与在途轮的提问，重放与基线不重
// 复）；无在途运行则快照后随即关流 resolve。服务端轮询间隙的 `: ping`
// 注释行不带 data 载荷，解析时自然忽略。signal 取消即中止读取（切会话
// 时由调用方触发）。合成运行的锚点事件不回调。
export async function consumeDialogueHistory(
  threadId: string,
  handlers: DialogueHistoryStreamHandlers,
  signal?: AbortSignal,
): Promise<void> {
  const res = await authFetch(`${dialogueBase}/history`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ threadId, follow: true }),
    signal,
  })
  if (!res.ok) {
    throw await toApiError(res)
  }
  if (res.body === null) {
    return
  }
  const reader = res.body.getReader()
  const decoder = new TextDecoder()
  let buffer = ''
  let snapshotSeen = false
  try {
    for (;;) {
      const { done, value } = await reader.read()
      if (done) {
        return
      }
      buffer += decoder.decode(value, { stream: true })
      let newline = buffer.indexOf('\n')
      while (newline !== -1) {
        const line = buffer.slice(0, newline).replace(/\r$/, '')
        buffer = buffer.slice(newline + 1)
        if (line.startsWith('data:')) {
          const raw = line.slice(5).trim()
          if (raw !== '') {
            let event: Event | null = null
            try {
              event = JSON.parse(raw) as Event
            } catch {
              // 非 JSON 行（心跳注释等）忽略。
            }
            if (event !== null && !skipSyntheticEvent(event, snapshotSeen)) {
              if (event.type === 'MESSAGES_SNAPSHOT') {
                snapshotSeen = true
                handlers.onSnapshot(messagesToItems(event.messages ?? [], event.rawEvent))
              } else {
                handlers.onEvent(event)
              }
            }
          }
        }
        newline = buffer.indexOf('\n')
      }
    }
  } finally {
    try {
      await reader.cancel()
    } catch {
      // 流已关闭时取消失败无需处理。
    }
  }
}

// skipSyntheticEvent 判定是否跳过快照合成运行的锚点事件：RUN_STARTED 仅
// 跳过合成 runId（其锚点在快照前；真实 runId 的 START 是在途运行的整轮
// 重放开端，放行交给 reducer 置 running）；终态仅跳过合成 runId（在途
// 运行的真实终态要交给调用方收敛 running 态）。
function skipSyntheticEvent(event: Event, snapshotSeen: boolean): boolean {
  if (event.type === 'RUN_STARTED') {
    return event.runId === snapshotRunID
  }
  if (event.type === 'RUN_FINISHED' || event.type === 'RUN_ERROR') {
    // RunErrorEvent 的协议形状不携带 runId（RUN_FINISHED 独有），错误终
    // 态必属在途运行、不可能是合成锚点，原样放行。
    return event.type === 'RUN_FINISHED' && event.runId === snapshotRunID
  }
  return snapshotSeen && event.type === 'MESSAGES_SNAPSHOT'
}

// mainlineQuestions 按主线序取提问节点（树投影与消息映射的基准序）。
export function mainlineQuestions(tree: DialogueTree): DialogueNodeDTO[] {
  return tree.mainline
    .map((nodeId) => tree.nodes.find((node) => node.nodeId === nodeId))
    .filter((node): node is DialogueNodeDTO => node !== undefined && node.kind === 'q')
}

// forkGroupOf 返回某提问所在分叉组的全部兄弟（同 parent 的 Q，按
// siblingOrder 从左到右）；根组 parentId 为空串。
export function forkGroupOf(tree: DialogueTree, parentId: string): DialogueNodeDTO[] {
  return tree.nodes
    .filter((node) => node.kind === 'q' && node.parentId === parentId)
    .sort((a, b) => a.siblingOrder - b.siblingOrder || a.nodeId.localeCompare(b.nodeId))
}
