// 会话级工具箱覆盖的前端契约：与思考强度同构——偏好按 threadId 存
// localStorage（键 grape.toolbox.<threadId>），经 AG-UI forwardedProps
// （键 toolboxes，形状 {<工具箱名>: 布尔}）随每次运行下发；后端按
// 「运行覆盖 > 用户级 > 缺省启用」解析（agui/thinking.ts 是思考强度的
// 对应物）。浏览器本地记忆不落库、不建会话：新会话可发首条消息前预配
// 置，刷新/换设备/清存储后回落用户级或缺省。

const storageKeyPrefix = 'grape.toolbox.'

// loadToolboxOverrides 读取一个会话的覆盖表：存储不可用或值非法时回落
// 空表（全部继承用户级/缺省）。
export function loadToolboxOverrides(threadId: string): Record<string, boolean> {
  try {
    const raw = localStorage.getItem(storageKeyPrefix + threadId)
    if (raw === null) {
      return {}
    }
    const parsed = JSON.parse(raw) as unknown
    if (parsed === null || typeof parsed !== 'object') {
      return {}
    }
    const out: Record<string, boolean> = {}
    for (const [name, value] of Object.entries(parsed as Record<string, unknown>)) {
      if (typeof value === 'boolean') {
        out[name] = value
      }
    }
    return out
  } catch {
    return {}
  }
}

// saveToolboxOverride 写/清一个会话内某工具箱的覆盖：enabled 为 null 表示
// 清除该条覆盖（回落用户级/缺省）；存储不可用只影响记忆，不影响本次
// 运行前后的展示。
export function saveToolboxOverride(threadId: string, name: string, enabled: boolean | null): void {
  try {
    const key = storageKeyPrefix + threadId
    const overrides = loadToolboxOverrides(threadId)
    if (enabled === null) {
      delete overrides[name]
    } else {
      overrides[name] = enabled
    }
    if (Object.keys(overrides).length === 0) {
      localStorage.removeItem(key)
      return
    }
    localStorage.setItem(key, JSON.stringify(overrides))
  } catch {
    // 忽略存储失败。
  }
}

// buildToolboxForwardedProps 构造运行请求的 forwardedProps 增量：无覆盖
// 时返回空对象（调用方展开合并即可），有覆盖时下发 toolboxes 键。
export function buildToolboxForwardedProps(threadId: string): { toolboxes?: Record<string, boolean> } {
  const overrides = loadToolboxOverrides(threadId)
  if (Object.keys(overrides).length === 0) {
    return {}
  }
  return { toolboxes: overrides }
}
