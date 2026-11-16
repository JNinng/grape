import type { ChatItem } from './events'
import { messagesToItems } from './events'
import { collectSnapshotMessages } from './history'
import { authFetch } from '../api/http'
import { toApiError } from '../api/toApiError'

// 对话树（可重编辑提问）端点封装：树数据、提问创建、回答提交、主线
// 切换与主线过滤快照（SSE，形状对齐 /agui/history，解析复用既有快照
// 管线）。所有请求只携带业务参数，归属由服务端认证身份决定。

// DialogueNodeDTO 是树节点投影：parentId 为空串即根节点；runId 仅回答
// 节点有值（随回答提交落库，主线快照按运行边界过滤的关联键）。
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

// submitDialogueAnswer 流结束后提交回答节点并记录 runId（重复提交被
// 服务端 409 拒绝，幂等忽略）。
export async function submitDialogueAnswer(threadId: string, nodeId: string, runId: string): Promise<void> {
  const res = await authFetch(`${dialogueBase}/answer`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ threadId, nodeId, runId }),
  })
  if (!res.ok) {
    throw await toApiError(res)
  }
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

// fetchDialogueHistory 拉取主线过滤快照并折叠为渲染项：POST SSE，解析
// 复用 /agui/history 的快照管线（首个 MESSAGES_SNAPSHOT 即回放）。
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
