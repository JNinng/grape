import { authFetch } from './http'
import { toApiError } from './toApiError'
import type { DynamicQuery } from './query'

// AgentPipelineCallService 各端点（api/agent/v1/pipeline_call.proto）的前端客户端：
// 管线调用日志只读查询（系统设置「管线调用日志」管理页）。序列化口径与后端
// jsoncodec（protojson 覆盖）一致：字段小驼峰、int64 为字符串、时间为
// RFC3339、optional 未设置时省略。input/output 摘要与 error 是落库时已
// 脱敏的形态，直接渲染；inputTokens / outputTokens / documentId /
// durationMs 缺省是「未上报 / 无文档事实 / 未记录」，不以 0 冒充。

export interface PipelineCallDTO {
  id: string
  userId: string
  traceId?: string
  scenario: string
  modelKey?: string
  endpoint?: string
  documentId?: string
  inputSummary?: string
  outputSummary?: string
  inputTokens?: number
  outputTokens?: number
  durationMs?: number
  status: string
  error?: string
  createdBy: string
  createdAt: string
}

// PipelineCallSetDTO 对齐 agent.v1.PipelineCallLogSet。
export interface PipelineCallSetDTO {
  items: PipelineCallDTO[]
  total?: string
  hasMore: boolean
  nextCursor: string
  page: number
}

// listPipelineCalls 调用 POST /v1/agent/pipeline-calls/list（body: "query"）。
// 零命中时响应没有 items 键，补齐为空数组。
export async function listPipelineCalls(query?: DynamicQuery): Promise<PipelineCallSetDTO> {
  const res = await authFetch('/v1/agent/pipeline-calls/list', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(query ?? {}),
  })
  if (!res.ok) {
    throw await toApiError(res)
  }
  const set = (await res.json()) as PipelineCallSetDTO
  return { ...set, items: set.items ?? [] }
}
