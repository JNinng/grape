import { describe, expect, it } from 'vitest'
import { forkGroupOf, mainlineQuestions, type DialogueTree } from './dialogue'

// 对话树投影助手的纯函数单测：主线提问序与分叉组兄弟序是重编辑映射与
// ‹ i/n › 控件的基准，错位即编辑错节点、切换错方向。

function treeWith(nodes: DialogueTree['nodes'], mainline: string[]): DialogueTree {
  return { threadId: 't', nodes, mainline }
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
