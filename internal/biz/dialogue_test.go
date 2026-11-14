package biz

import (
	"context"
	"testing"
)

// fakeDialogueRepo 是对话树仓储替身：节点收进内存切片，按 ListThread
// 语义投影（真实仓储的分叉组清零与序号推导在用例层已覆盖，替身只维护
// 树形状不变量）。
type fakeDialogueRepo struct {
	nodes []*DialogueNode
}

func (f *fakeDialogueRepo) CreateQuestion(_ context.Context, _ Identity, node *DialogueNode) error {
	// 组内清零 → max+1 定序 → 插入并置位（替身按仓储契约执行）。
	max := int32(0)
	for _, existing := range f.nodes {
		if existing.ThreadID == node.ThreadID && existing.Kind == DialogueNodeKindQuestion &&
			existing.ParentID == node.ParentID {
			existing.Selected = false
			if existing.SiblingOrder > max {
				max = existing.SiblingOrder
			}
		}
	}
	node.SiblingOrder = max + 1
	node.Selected = true
	f.nodes = append(f.nodes, node)
	return nil
}

func (f *fakeDialogueRepo) SubmitAnswer(_ context.Context, _ Identity, node *DialogueNode) error {
	f.nodes = append(f.nodes, node)
	return nil
}

func (f *fakeDialogueRepo) FindNode(_ context.Context, _ Identity, nodeID string) (*DialogueNode, error) {
	for _, node := range f.nodes {
		if node.NodeID == nodeID {
			return node, nil
		}
	}
	return nil, ErrDialogueNodeNotFound
}

func (f *fakeDialogueRepo) ListThread(_ context.Context, _ Identity, threadID string) ([]*DialogueNode, error) {
	var out []*DialogueNode
	for _, node := range f.nodes {
		if node.ThreadID == threadID {
			out = append(out, node)
		}
	}
	return out, nil
}

func (f *fakeDialogueRepo) ListThreads(_ context.Context, _ Identity) ([]*DialogueThread, error) {
	return nil, nil
}

func (f *fakeDialogueRepo) SwitchMainline(_ context.Context, _ Identity, threadID, nodeID string) error {
	for _, node := range f.nodes {
		if node.ThreadID != threadID {
			continue
		}
		if node.Kind != DialogueNodeKindQuestion {
			continue
		}
		// 组内清零 + 目标置位（替身按仓储契约执行）。
		node.Selected = node.NodeID == nodeID
	}
	return nil
}

func q(threadID, nodeID, parentID string, order int32, selected bool) *DialogueNode {
	return &DialogueNode{ThreadID: threadID, NodeID: nodeID, ParentID: parentID,
		Kind: DialogueNodeKindQuestion, SiblingOrder: order, Selected: selected}
}

func a(threadID, nodeID, parentID string, runID string) *DialogueNode {
	return &DialogueNode{ThreadID: threadID, NodeID: nodeID, ParentID: parentID,
		Kind: DialogueNodeKindAnswer, RunID: runID}
}

func TestDialogueMainline_walks_selected_siblings(t *testing.T) {
	// 根组两个兄弟（Q2 为主线），Q2 之下一轮 Q3（途经 A1）。
	nodes := []*DialogueNode{
		q("t", "n1", "", 1, false),
		q("t", "n2", "", 2, true),
		a("t", "a1", "n2", "r2"),
		q("t", "n3", "a1", 1, true),
	}
	mainline := DialogueMainline(nodes)
	if len(mainline) != 3 || mainline[0].NodeID != "n2" || mainline[1].NodeID != "a1" || mainline[2].NodeID != "n3" {
		t.Fatalf("mainline = %v, want [n2 a1 n3]", mainline)
	}
}

func TestDialogueMainline_falls_back_to_first_sibling_without_selection(t *testing.T) {
	nodes := []*DialogueNode{q("t", "b", "", 2, false), q("t", "a", "", 1, false)}
	mainline := DialogueMainline(nodes)
	if len(mainline) != 1 || mainline[0].NodeID != "a" {
		t.Fatalf("mainline = %v, want [a]", mainline)
	}
}

func TestDialogueFilterKey_builds_app_prefixed_chain(t *testing.T) {
	// n1 → a1 → n3：key 以 agent 名为基段、途经 A。
	nodes := []*DialogueNode{
		q("t", "n1", "", 1, true),
		a("t", "a1", "n1", "r1"),
		q("t", "n3", "a1", 1, true),
	}
	key, err := DialogueFilterKey("grape-agent", nodes, "n3")
	if err != nil {
		t.Fatalf("filter key: %v", err)
	}
	if key != "grape-agent/n1/a1/n3" {
		t.Fatalf("key = %s, want grape-agent/n1/a1/n3", key)
	}
}

func TestDialogueFilterKey_rejects_off_mainline_node(t *testing.T) {
	nodes := []*DialogueNode{q("t", "n1", "", 1, true), q("t", "n2", "", 2, false)}
	if _, err := DialogueFilterKey("grape-agent", nodes, "n2"); err == nil {
		t.Fatal("off-mainline node: want error, got none")
	}
}

func TestDialogueUsecase_continue_chains_on_mainline_leaf(t *testing.T) {
	repo := &fakeDialogueRepo{nodes: []*DialogueNode{
		q("t", "n1", "", 1, true),
		a("t", "a1", "n1", "r1"),
	}}
	uc := NewDialogueUsecase(repo)
	node, err := uc.CreateQuestion(context.Background(), Identity{TenantID: "t-1", UserID: 7}, "t", "next question", "")
	if err != nil {
		t.Fatalf("create question: %v", err)
	}
	if node.ParentID != "a1" {
		t.Fatalf("parent = %s, want a1", node.ParentID)
	}
}

func TestDialogueUsecase_edit_creates_sibling_in_same_group(t *testing.T) {
	repo := &fakeDialogueRepo{nodes: []*DialogueNode{q("t", "n1", "", 1, true)}}
	uc := NewDialogueUsecase(repo)
	node, err := uc.CreateQuestion(context.Background(), Identity{TenantID: "t-1", UserID: 7}, "t", "edited question", "n1")
	if err != nil {
		t.Fatalf("edit question: %v", err)
	}
	if node.ParentID != "" {
		t.Fatalf("parent = %s, want root", node.ParentID)
	}
	mainline := DialogueMainline(repo.nodes)
	if len(mainline) != 1 || mainline[0].NodeID != node.NodeID {
		t.Fatalf("edited question should take over the mainline, got %v (want %s)", mainline, node.NodeID)
	}
}

func TestDialogueUsecase_switch_moves_selection_within_group(t *testing.T) {
	repo := &fakeDialogueRepo{nodes: []*DialogueNode{
		q("t", "n1", "", 1, true),
		q("t", "n2", "", 2, false),
	}}
	uc := NewDialogueUsecase(repo)
	if err := uc.Switch(context.Background(), Identity{TenantID: "t-1", UserID: 7}, "n2", "left"); err != nil {
		t.Fatalf("switch: %v", err)
	}
	mainline := DialogueMainline(repo.nodes)
	if len(mainline) != 1 || mainline[0].NodeID != "n1" {
		t.Fatalf("mainline after switch = %v, want [n1]", mainline)
	}
	if err := uc.Switch(context.Background(), Identity{TenantID: "t-1", UserID: 7}, "n1", "left"); err == nil {
		t.Fatal("leftmost switch left: want error, got none")
	}
}

func TestDialogueUsecase_resolve_filter_key_verifies_thread(t *testing.T) {
	repo := &fakeDialogueRepo{nodes: []*DialogueNode{q("t", "n1", "", 1, true)}}
	uc := NewDialogueUsecase(repo)
	auth := Identity{TenantID: "t-1", UserID: 7}
	if _, err := uc.ResolveFilterKey(context.Background(), auth, "grape-agent", "other", "n1"); err != ErrDialogueNodeNotFound {
		t.Fatalf("thread mismatch: want ErrDialogueNodeNotFound, got %v", err)
	}
	key, err := uc.ResolveFilterKey(context.Background(), auth, "grape-agent", "t", "n1")
	if err != nil || key != "grape-agent/n1" {
		t.Fatalf("key = %s err = %v, want grape-agent/n1 <nil>", key, err)
	}
}

func TestDialogueUsecase_mainline_filter_key_falls_back_to_leaf_question(t *testing.T) {
	repo := &fakeDialogueRepo{nodes: []*DialogueNode{
		q("t", "n1", "", 1, true),
		a("t", "a1", "n1", "r1"),
	}}
	uc := NewDialogueUsecase(repo)
	key, err := uc.MainlineFilterKey(context.Background(), Identity{TenantID: "t-1", UserID: 7}, "grape-agent", "t")
	if err != nil {
		t.Fatalf("mainline filter key: %v", err)
	}
	if key != "grape-agent/n1" {
		t.Fatalf("key = %s, want grape-agent/n1 (leaf answer falls back to its question)", key)
	}
}

func TestDialogueUsecase_thread_has_tree(t *testing.T) {
	repo := &fakeDialogueRepo{}
	uc := NewDialogueUsecase(repo)
	auth := Identity{TenantID: "t-1", UserID: 7}
	has, err := uc.ThreadHasTree(context.Background(), auth, "t")
	if err != nil || has {
		t.Fatalf("empty tree: has = %t err = %v, want false <nil>", has, err)
	}
	if _, err := uc.CreateQuestion(context.Background(), auth, "t", "first", ""); err != nil {
		t.Fatalf("create root question: %v", err)
	}
	if has, _ = uc.ThreadHasTree(context.Background(), auth, "t"); !has {
		t.Fatal("tree after first question: want true")
	}
}
