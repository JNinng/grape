import { authFetch } from './http'
import { toApiError } from './toApiError'

// 工具箱启停端点（GET/POST /agui/toolboxes）的 DTO：本端点只承载用户级
// 默认值（作用于该用户全部会话）。会话级覆盖与思考强度同构——偏好存浏
// 览器本地 per-thread（agui/toolboxPrefs.ts），经 forwardedProps 随每次运
// 行下发，不经本端点，因此这里的 userEnabled 为 null 表示未设置（缺省
// 启用），不存在会话级字段。
export interface ToolboxState {
  name: string
  description: string
  userEnabled: boolean | null
}

// fetchToolboxes 拉取工具箱清单与用户级状态。
export async function fetchToolboxes(): Promise<ToolboxState[]> {
  const res = await authFetch('/agui/toolboxes')
  if (!res.ok) {
    throw await toApiError(res)
  }
  const body = (await res.json()) as { toolboxes?: ToolboxState[] }
  return body.toolboxes ?? []
}

// setToolboxEnabled 写用户级启停值。reset 语义走 resetToolbox（两参数
// 互斥）。
export async function setToolboxEnabled(input: { toolbox: string; enabled: boolean }): Promise<void> {
  const res = await authFetch('/agui/toolboxes', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
  if (!res.ok) {
    throw await toApiError(res)
  }
}

// resetToolbox 清空用户级启停值（回落缺省启用）。
export async function resetToolbox(input: { toolbox: string }): Promise<void> {
  const res = await authFetch('/agui/toolboxes', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ ...input, reset: true }),
  })
  if (!res.ok) {
    throw await toApiError(res)
  }
}
