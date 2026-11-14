import { afterEach, describe, expect, it } from 'vitest'
import { buildToolboxForwardedProps, loadToolboxOverrides, saveToolboxOverride } from './toolboxPrefs'

// toolboxPrefs 直测：per-thread 覆盖的读写与 forwardedProps 构造，非法
// 存储值一律回落空表（继承用户级/缺省）。

afterEach(() => {
  localStorage.clear()
})

describe('loadToolboxOverrides', () => {
  it('returns_an_empty_map_when_nothing_is_stored', () => {
    expect(loadToolboxOverrides('thread-1')).toEqual({})
  })

  it('round_trips_stored_overrides_per_thread', () => {
    saveToolboxOverride('thread-1', 'knowledge', false)
    saveToolboxOverride('thread-2', 'knowledge', true)

    expect(loadToolboxOverrides('thread-1')).toEqual({ knowledge: false })
    expect(loadToolboxOverrides('thread-2')).toEqual({ knowledge: true })
  })

  it('falls_back_to_an_empty_map_on_corrupted_storage', () => {
    localStorage.setItem('grape.toolbox.thread-1', 'not-json')
    expect(loadToolboxOverrides('thread-1')).toEqual({})

    localStorage.setItem('grape.toolbox.thread-1', JSON.stringify({ knowledge: 'yes', other: true }))
    expect(loadToolboxOverrides('thread-1')).toEqual({ other: true })
  })
})

describe('saveToolboxOverride', () => {
  it('removes_the_key_when_cleared_and_cleans_up_the_storage_entry', () => {
    saveToolboxOverride('thread-1', 'knowledge', false)
    saveToolboxOverride('thread-1', 'knowledge', null)

    expect(loadToolboxOverrides('thread-1')).toEqual({})
    expect(localStorage.getItem('grape.toolbox.thread-1')).toBeNull()
  })
})

describe('buildToolboxForwardedProps', () => {
  it('omits_the_toolboxes_key_when_no_overrides_exist', () => {
    expect(buildToolboxForwardedProps('thread-1')).toEqual({})
  })

  it('carries_the_override_map_when_set', () => {
    saveToolboxOverride('thread-1', 'knowledge', false)
    expect(buildToolboxForwardedProps('thread-1')).toEqual({ toolboxes: { knowledge: false } })
  })
})
