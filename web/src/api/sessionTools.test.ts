import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { LoginReply } from '../api/types'
import { clearSession, setSession } from '../auth/store'
import { fetchToolboxes, resetToolbox, setToolboxEnabled } from './sessionTools'

const fetchMock = vi.fn<typeof fetch>()

beforeEach(() => {
  vi.stubGlobal('fetch', fetchMock)
  setSession(loginReply('access-1', 'refresh-1'))
})

afterEach(() => {
  clearSession()
  vi.unstubAllGlobals()
  fetchMock.mockReset()
})

function loginReply(accessToken: string, refreshToken: string): LoginReply {
  return {
    tokenType: 'Bearer',
    accessToken,
    refreshToken,
    expiresAt: '2026-01-01T00:00:00Z',
    user: { id: '7', tenantId: 't-1', name: 'alice', nickname: 'Alice' },
  }
}

function jsonResponse(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })
}

describe('fetchToolboxes', () => {
  it('requests_the_list_and_returns_user_level_states', async () => {
    fetchMock.mockResolvedValue(
      jsonResponse(200, {
        toolboxes: [
          { name: 'knowledge', description: 'internal knowledge base', userEnabled: null },
        ],
      }),
    )

    const toolboxes = await fetchToolboxes()

    expect(fetchMock.mock.calls[0][0]).toBe('/agui/toolboxes')
    expect(toolboxes).toHaveLength(1)
    expect(toolboxes[0]).toMatchObject({ name: 'knowledge', userEnabled: null })
  })

  it('returns_an_empty_list_when_the_body_has_no_toolboxes', async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, {}))

    const toolboxes = await fetchToolboxes()

    expect(toolboxes).toEqual([])
  })

  it('propagates_the_backend_error_message_on_failure', async () => {
    fetchMock.mockResolvedValue(jsonResponse(401, { message: 'token expired' }))

    await expect(fetchToolboxes()).rejects.toThrow('token expired')
  })
})

describe('setToolboxEnabled', () => {
  it('posts_the_user_level_write_without_session_fields', async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, {}))

    await setToolboxEnabled({ toolbox: 'knowledge', enabled: false })

    const [, init] = fetchMock.mock.calls[0]
    expect(init?.method).toBe('POST')
    expect(JSON.parse(String(init?.body))).toEqual({ toolbox: 'knowledge', enabled: false })
  })

  it('propagates_the_backend_error_message_on_failure', async () => {
    fetchMock.mockResolvedValue(jsonResponse(400, { message: 'unknown toolbox' }))

    await expect(setToolboxEnabled({ toolbox: 'other', enabled: true })).rejects.toThrow('unknown toolbox')
  })
})

describe('resetToolbox', () => {
  it('posts_reset_true_and_ignores_enabled', async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, {}))

    await resetToolbox({ toolbox: 'knowledge' })

    const [, init] = fetchMock.mock.calls[0]
    expect(init?.method).toBe('POST')
    expect(JSON.parse(String(init?.body))).toEqual({ toolbox: 'knowledge', reset: true })
  })

  it('propagates_the_backend_error_message_on_failure', async () => {
    fetchMock.mockResolvedValue(jsonResponse(500, { message: 'internal error' }))

    await expect(resetToolbox({ toolbox: 'knowledge' })).rejects.toThrow('internal error')
  })
})
