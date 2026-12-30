import { describe, expect, it } from 'vitest'
import { createChatAgent } from './agent'

// createChatAgent 直测：chat 端点必须配置为前缀根的最终 URL（带尾斜杠），
// 无尾斜杠形式会被网关 307 规整，而 HttpAgent 拒绝跟随重定向。
describe('createChatAgent', () => {
  it('configures_the_final_chat_endpoint_url_with_trailing_slash', () => {
    const agent = createChatAgent({ threadId: 'thread-1' })

    expect(agent.url).toBe('/agui/')
    expect(agent.threadId).toBe('thread-1')
  })
})
