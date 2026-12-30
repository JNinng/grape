package biz

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeDialogueRepo 是对话树仓储替身：节点收进内存切片，按 ListThread
// 语义投影（真实仓储的分叉组清零与序号推导在用例层已覆盖，替身只维护
// 树形状不变量）；names 模拟会话级名称（只在缺失时补默认名）。
type fakeDialogueRepo struct {
	nodes []*DialogueNode
	names map[string]string
}

func (f *fakeDialogueRepo) CreateQuestion(_ context.Context, _ Identity, node *DialogueNode, defaultName string) error {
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
	if defaultName != "" {
		if f.names == nil {
			f.names = make(map[string]string)
		}
		if _, ok := f.names[node.ThreadID]; !ok {
			f.names[node.ThreadID] = defaultName
		}
	}
	return nil
}

func (f *fakeDialogueRepo) SubmitAnswer(_ context.Context, _ Identity, node *DialogueNode) error {
	// A 行部分唯一索引契约：同提问已有回答行即冲突（替身按仓储契约执行）。
	for _, existing := range f.nodes {
		if existing.ThreadID == node.ThreadID && existing.Kind == DialogueNodeKindAnswer &&
			existing.ParentID == node.ParentID {
			return ErrDialogueAnswerExists
		}
	}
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

func (f *fakeDialogueRepo) ListThreadNames(_ context.Context, _ Identity, threadIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(threadIDs))
	for _, id := range threadIDs {
		if name, ok := f.names[id]; ok {
			out[id] = name
		}
	}
	return out, nil
}

func (f *fakeDialogueRepo) RenameThread(_ context.Context, _ Identity, threadID, name string) error {
	if _, ok := f.names[threadID]; !ok {
		return ErrDialogueThreadNotFound
	}
	f.names[threadID] = name
	return nil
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

// legacyDialogueFilterKey 是共享父链构造引入前的参照实现（主线前缀逐段
// 拼接），用于锁定 DialogueFilterKey 对主线上节点的逐字节等价——路径改
// 按父链构造后，既有合法输入的 key 不得有任何变化。
func legacyDialogueFilterKey(appName string, nodes []*DialogueNode, qNodeID string) (string, error) {
	if appName == "" || qNodeID == "" {
		return "", errors.New("dialogue: empty app name or node id")
	}
	mainline := DialogueMainline(nodes)
	ids := make([]string, 0, len(mainline))
	found := false
	for _, node := range mainline {
		ids = append(ids, node.NodeID)
		if node.NodeID == qNodeID {
			found = true
			break
		}
	}
	if !found {
		return "", errors.New("dialogue: node not on mainline")
	}
	return appName + "/" + strings.Join(ids, "/"), nil
}

func TestDialogueFilterKey_matches_legacy_mainline_prefix(t *testing.T) {
	// 主线上的各深度节点（含以 A 行 id 直查的入参）与旧构造逐字节一致。
	trees := []struct {
		name  string
		nodes []*DialogueNode
	}{
		{"root question", []*DialogueNode{q("t", "n1", "", 1, true)}},
		{"chain via answers", []*DialogueNode{
			q("t", "n1", "", 1, true),
			a("t", "a1", "n1", "r1"),
			q("t", "n2", "a1", 1, true),
			a("t", "a2", "n2", "r2"),
			q("t", "n3", "a2", 1, true),
		}},
		{"selected sibling fork", []*DialogueNode{
			q("t", "n1", "", 1, true),
			q("t", "n2", "", 2, true),
			a("t", "a1", "n2", "r2"),
		}},
		{"unanswered leaf question", []*DialogueNode{
			q("t", "n1", "", 1, true),
			a("t", "a1", "n1", "r1"),
			q("t", "n2", "a1", 1, true),
		}},
	}
	for _, tree := range trees {
		mainline := DialogueMainline(tree.nodes)
		for _, node := range mainline {
			want, wantErr := legacyDialogueFilterKey("grape-agent", tree.nodes, node.NodeID)
			got, err := DialogueFilterKey("grape-agent", tree.nodes, node.NodeID)
			if (err != nil) != (wantErr != nil) || got != want {
				t.Fatalf("%s node %s: key = (%q, %v), want (%q, %v)", tree.name, node.NodeID, got, err, want, wantErr)
			}
		}
	}
}

func TestDialogueFilterKey_rejects_off_mainline_with_valid_parent_chain(t *testing.T) {
	// 节点存在、父链完整但已被切出主线：前置条件仍拒绝（live 防线不变）。
	nodes := []*DialogueNode{
		q("t", "n1", "", 1, true),
		a("t", "a1", "n1", "r1"),
		q("t", "n2", "a1", 1, false),
		q("t", "n2x", "a1", 2, true),
	}
	if _, err := DialogueFilterKey("grape-agent", nodes, "n2"); err == nil {
		t.Fatal("off-mainline node with valid parent chain: want error, got none")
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

func TestDialogueUsecase_mainline_leaf_question(t *testing.T) {
	auth := Identity{TenantID: "t-1", UserID: 7}
	uc := NewDialogueUsecase(&fakeDialogueRepo{nodes: []*DialogueNode{
		q("t", "n1", "", 1, true),
		a("t", "a1", "n1", "r1"),
		q("t", "n2", "a1", 1, true),
		a("t", "a2", "n2", "r2"),
	}})
	leaf, err := uc.MainlineLeafQuestion(context.Background(), auth, "t")
	if err != nil || leaf != "n2" {
		t.Fatalf("leaf = %s err = %v, want n2 (answer leaf falls back to its question)", leaf, err)
	}
	// 叶为 Q 时原样返回。
	uc2 := NewDialogueUsecase(&fakeDialogueRepo{nodes: []*DialogueNode{q("t", "n1", "", 1, true)}})
	if leaf, err = uc2.MainlineLeafQuestion(context.Background(), auth, "t"); err != nil || leaf != "n1" {
		t.Fatalf("leaf = %s err = %v, want n1", leaf, err)
	}
	// 存量无树会话 NotFound。
	uc3 := NewDialogueUsecase(&fakeDialogueRepo{})
	if _, err = uc3.MainlineLeafQuestion(context.Background(), auth, "t"); !errors.Is(err, ErrDialogueNodeNotFound) {
		t.Fatalf("empty tree err = %v, want ErrDialogueNodeNotFound", err)
	}
}

func TestDialogueUsecase_anchor_answer_is_idempotent(t *testing.T) {
	repo := &fakeDialogueRepo{nodes: []*DialogueNode{q("t", "n1", "", 1, true)}}
	uc := NewDialogueUsecase(repo)
	auth := Identity{TenantID: "t-1", UserID: 7}
	ctx := context.Background()
	if err := uc.AnchorAnswer(ctx, auth, "t", "n1", "run-1"); err != nil {
		t.Fatalf("first anchor: %v", err)
	}
	// 重复锚定（同一提问已有 A 行）幂等成功，不产生第二行。
	if err := uc.AnchorAnswer(ctx, auth, "t", "n1", "run-2"); err != nil {
		t.Fatalf("duplicate anchor: %v", err)
	}
	answers := 0
	for _, node := range repo.nodes {
		if node.Kind == DialogueNodeKindAnswer {
			answers++
			if node.ParentID != "n1" || node.RunID != "run-1" {
				t.Fatalf("answer = %+v, want parent n1 run-1", node)
			}
		}
	}
	if answers != 1 {
		t.Fatalf("answer rows = %d, want 1", answers)
	}
}

func TestDialogueUsecase_anchor_answer_rejects_non_question_or_missing(t *testing.T) {
	uc := NewDialogueUsecase(&fakeDialogueRepo{nodes: []*DialogueNode{
		q("t", "n1", "", 1, true),
		a("t", "ax", "n1", "run-1"),
	}})
	auth := Identity{TenantID: "t-1", UserID: 7}
	ctx := context.Background()
	// 非提问节点（回答行）与未知节点的拒绝语义。
	if err := uc.AnchorAnswer(ctx, auth, "t", "ax", "run-2"); !errors.Is(err, ErrDialogueInvalidArgument) {
		t.Fatalf("anchor on answer err = %v, want ErrDialogueInvalidArgument", err)
	}
	if err := uc.AnchorAnswer(ctx, auth, "t", "missing", "run-2"); !errors.Is(err, ErrDialogueNodeNotFound) {
		t.Fatalf("anchor on missing node err = %v, want ErrDialogueNodeNotFound", err)
	}
}

func TestDefaultDialogueThreadName_normalizes_whitespace(t *testing.T) {
	got := defaultDialogueThreadName("  第一行\n\n第二行\t第三行  ")
	if got != "第一行 第二行 第三行" {
		t.Fatalf("default name = %q, want normalized single-line text", got)
	}
}

func TestDefaultDialogueThreadName_truncates_by_rune(t *testing.T) {
	content := strings.Repeat("会", dialogueThreadNameLimit+5)
	got := defaultDialogueThreadName(content)
	want := strings.Repeat("会", dialogueThreadNameLimit) + "…"
	if got != want {
		t.Fatalf("default name = %q, want %d runes + ellipsis", got, dialogueThreadNameLimit)
	}
	// 恰好等于上限时不加省略号。
	if got := defaultDialogueThreadName(strings.Repeat("名", dialogueThreadNameLimit)); got != strings.Repeat("名", dialogueThreadNameLimit) {
		t.Fatalf("default name at limit must not be truncated: %q", got)
	}
}

func TestDialogueUsecase_root_question_sets_name_once(t *testing.T) {
	repo := &fakeDialogueRepo{}
	uc := NewDialogueUsecase(repo)
	auth := Identity{TenantID: "t-1", UserID: 7}
	root, err := uc.CreateQuestion(context.Background(), auth, "t", "首个提问", "")
	if err != nil {
		t.Fatalf("create root question: %v", err)
	}
	if repo.names["t"] != "首个提问" {
		t.Fatalf("name = %q, want default from first question", repo.names["t"])
	}
	if err := uc.RenameThread(context.Background(), auth, "t", "用户改名"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	// 重编辑根提问会再走一次根命名路径，但名称行已存在：不得覆盖。
	if _, err := uc.CreateQuestion(context.Background(), auth, "t", "重编辑提问", root.NodeID); err != nil {
		t.Fatalf("edit root question: %v", err)
	}
	if repo.names["t"] != "用户改名" {
		t.Fatalf("name = %q after root edit, want user rename preserved", repo.names["t"])
	}
}

func TestDialogueUsecase_rename_validates_name(t *testing.T) {
	repo := &fakeDialogueRepo{names: map[string]string{"t": "默认名"}}
	uc := NewDialogueUsecase(repo)
	auth := Identity{TenantID: "t-1", UserID: 7}
	for _, name := range []string{"", "   ", "\t\n", strings.Repeat("长", dialogueThreadNameMaxRunes+1)} {
		if err := uc.RenameThread(context.Background(), auth, "t", name); err != ErrDialogueInvalidArgument {
			t.Fatalf("rename(%q) err = %v, want ErrDialogueInvalidArgument", name, err)
		}
	}
	if err := uc.RenameThread(context.Background(), auth, "t", "  合法名  "); err != nil {
		t.Fatalf("rename valid name: %v", err)
	}
	if repo.names["t"] != "合法名" {
		t.Fatalf("name = %q, want trimmed name", repo.names["t"])
	}
	if err := uc.RenameThread(context.Background(), auth, "missing", "任意名"); err != ErrDialogueThreadNotFound {
		t.Fatalf("rename missing thread err = %v, want ErrDialogueThreadNotFound", err)
	}
}

func TestDialogueUsecase_list_thread_names_projects_known_threads(t *testing.T) {
	repo := &fakeDialogueRepo{names: map[string]string{"t1": "甲", "t2": "乙"}}
	uc := NewDialogueUsecase(repo)
	names, err := uc.ListThreadNames(context.Background(), Identity{TenantID: "t-1", UserID: 7}, []string{"t1", "missing"})
	if err != nil {
		t.Fatalf("list thread names: %v", err)
	}
	if len(names) != 1 || names["t1"] != "甲" {
		t.Fatalf("names = %v, want only known thread t1", names)
	}
}

func TestDialogueUsecase_parent_chain_filter_key_off_mainline_question(t *testing.T) {
	// 被承接轮次已被切出主线（n2 的分叉组改选 n2x）：按父链返回其原始
	// 运行的 key，与主线无关。
	repo := &fakeDialogueRepo{nodes: []*DialogueNode{
		q("t", "n1", "", 1, true),
		a("t", "a1", "n1", "r0"),
		q("t", "n2", "a1", 1, false),
		a("t", "a2", "n2", "r1"),
		q("t", "n2x", "a1", 2, true),
	}}
	uc := NewDialogueUsecase(repo)
	auth := Identity{TenantID: "t-1", UserID: 7}
	key, err := uc.ParentChainFilterKey(context.Background(), auth, "grape-agent", "t", "n2")
	if err != nil {
		t.Fatalf("parent chain filter key: %v", err)
	}
	if key != "grape-agent/n1/a1/n2" {
		t.Fatalf("key = %s, want grape-agent/n1/a1/n2 (source round's original key)", key)
	}
	// 同一节点在 ResolveFilterKey 下因不在主线被拒绝：两方法的分界。
	if _, err := uc.ResolveFilterKey(context.Background(), auth, "grape-agent", "t", "n2"); err == nil {
		t.Fatal("off-mainline question via ResolveFilterKey: want error, got none")
	}
}

func TestDialogueUsecase_parent_chain_filter_key_on_mainline_matches_resolve(t *testing.T) {
	repo := &fakeDialogueRepo{nodes: []*DialogueNode{
		q("t", "n1", "", 1, true),
		a("t", "a1", "n1", "r0"),
		q("t", "n2", "a1", 1, true),
	}}
	uc := NewDialogueUsecase(repo)
	auth := Identity{TenantID: "t-1", UserID: 7}
	ctx := context.Background()
	parent, err := uc.ParentChainFilterKey(ctx, auth, "grape-agent", "t", "n2")
	if err != nil {
		t.Fatalf("parent chain filter key: %v", err)
	}
	resolved, err := uc.ResolveFilterKey(ctx, auth, "grape-agent", "t", "n2")
	if err != nil {
		t.Fatalf("resolve filter key: %v", err)
	}
	if parent != resolved {
		t.Fatalf("parent chain key = %s, resolve key = %s, want identical on mainline", parent, resolved)
	}
}

func TestDialogueUsecase_parent_chain_filter_key_accepts_answer_node(t *testing.T) {
	// nodeID 指向 A 行：回落其所属提问再按父链构造（与 ResolveFilterKey
	// 同一约定）。
	repo := &fakeDialogueRepo{nodes: []*DialogueNode{
		q("t", "n1", "", 1, true),
		a("t", "a1", "n1", "r0"),
		q("t", "n2", "a1", 1, false),
		a("t", "a2", "n2", "r1"),
		q("t", "n2x", "a1", 2, true),
	}}
	uc := NewDialogueUsecase(repo)
	key, err := uc.ParentChainFilterKey(context.Background(), Identity{TenantID: "t-1", UserID: 7}, "grape-agent", "t", "a2")
	if err != nil {
		t.Fatalf("parent chain filter key on answer: %v", err)
	}
	if key != "grape-agent/n1/a1/n2" {
		t.Fatalf("key = %s, want grape-agent/n1/a1/n2", key)
	}
}

func TestDialogueUsecase_parent_chain_filter_key_rejects_invisible_or_invalid(t *testing.T) {
	repo := &fakeDialogueRepo{nodes: []*DialogueNode{
		q("t", "n1", "", 1, true),
		a("t", "a1", "n1", "r0"),
	}}
	uc := NewDialogueUsecase(repo)
	auth := Identity{TenantID: "t-1", UserID: 7}
	ctx := context.Background()
	// 入参缺失。
	if _, err := uc.ParentChainFilterKey(ctx, auth, "", "t", "n1"); err != ErrDialogueInvalidArgument {
		t.Fatalf("empty app err = %v, want ErrDialogueInvalidArgument", err)
	}
	// 节点不存在（真实仓储按属主过滤，跨租户/跨用户同形 NotFound）。
	if _, err := uc.ParentChainFilterKey(ctx, auth, "grape-agent", "t", "missing"); !errors.Is(err, ErrDialogueNodeNotFound) {
		t.Fatalf("missing node err = %v, want ErrDialogueNodeNotFound", err)
	}
	// thread 与节点归属不一致。
	if _, err := uc.ParentChainFilterKey(ctx, auth, "grape-agent", "other", "n1"); !errors.Is(err, ErrDialogueNodeNotFound) {
		t.Fatalf("thread mismatch err = %v, want ErrDialogueNodeNotFound", err)
	}
}

func TestDialogueUsecase_parent_chain_filter_key_fails_closed_on_broken_chain(t *testing.T) {
	// 父链断裂（父节点缺失）与成环：一律错误，绝不回落。
	broken := &fakeDialogueRepo{nodes: []*DialogueNode{
		q("t", "n2", "ghost", 1, true),
	}}
	uc := NewDialogueUsecase(broken)
	if _, err := uc.ParentChainFilterKey(context.Background(), Identity{TenantID: "t-1", UserID: 7}, "grape-agent", "t", "n2"); err == nil {
		t.Fatal("broken parent chain: want error, got none")
	}
	cyclic := &fakeDialogueRepo{nodes: []*DialogueNode{
		q("t", "n1", "n2", 1, true),
		q("t", "n2", "n1", 2, false),
	}}
	if _, err := NewDialogueUsecase(cyclic).ParentChainFilterKey(context.Background(), Identity{TenantID: "t-1", UserID: 7}, "grape-agent", "t", "n2"); err == nil {
		t.Fatal("cyclic parent chain: want error, got none")
	}
}

func TestDialogueUsecase_question_by_run_id(t *testing.T) {
	repo := &fakeDialogueRepo{nodes: []*DialogueNode{
		q("t", "n1", "", 1, true),
		a("t", "a1", "n1", "r0"),
		q("t", "n2", "a1", 1, true),
		a("t", "a2", "n2", "r1"),
	}}
	uc := NewDialogueUsecase(repo)
	auth := Identity{TenantID: "t-1", UserID: 7}
	ctx := context.Background()
	node, err := uc.QuestionByRunID(ctx, auth, "t", "r1")
	if err != nil {
		t.Fatalf("question by run id: %v", err)
	}
	if node.NodeID != "n2" {
		t.Fatalf("question = %s, want n2 (parent of the answer row carrying r1)", node.NodeID)
	}
	// 未锚定的运行与未知 run_id 同为 NotFound。
	if _, err = uc.QuestionByRunID(ctx, auth, "t", "unanchored"); !errors.Is(err, ErrDialogueNodeNotFound) {
		t.Fatalf("unknown run err = %v, want ErrDialogueNodeNotFound", err)
	}
	// run_id 属于其他会话不可见。
	if _, err = uc.QuestionByRunID(ctx, auth, "other", "r1"); !errors.Is(err, ErrDialogueNodeNotFound) {
		t.Fatalf("foreign thread err = %v, want ErrDialogueNodeNotFound", err)
	}
	// 入参缺失。
	if _, err = uc.QuestionByRunID(ctx, auth, "t", ""); err != ErrDialogueInvalidArgument {
		t.Fatalf("empty run id err = %v, want ErrDialogueInvalidArgument", err)
	}
}

func TestDialogueUsecase_mainline_leaf_exposes_kind(t *testing.T) {
	auth := Identity{TenantID: "t-1", UserID: 7}
	ctx := context.Background()
	// 叶为 A：返回 A 节点本体（调用方可读 RunID）。
	uc := NewDialogueUsecase(&fakeDialogueRepo{nodes: []*DialogueNode{
		q("t", "n1", "", 1, true),
		a("t", "a1", "n1", "r1"),
	}})
	leaf, err := uc.MainlineLeaf(ctx, auth, "t")
	if err != nil || leaf.Kind != DialogueNodeKindAnswer || leaf.RunID != "r1" {
		t.Fatalf("leaf = %+v err = %v, want answer node with r1", leaf, err)
	}
	// 叶为 Q：返回提问节点本体。
	uc2 := NewDialogueUsecase(&fakeDialogueRepo{nodes: []*DialogueNode{q("t", "n1", "", 1, true)}})
	if leaf, err = uc2.MainlineLeaf(ctx, auth, "t"); err != nil || leaf.Kind != DialogueNodeKindQuestion {
		t.Fatalf("leaf = %+v err = %v, want question node", leaf, err)
	}
	// 存量无树会话 NotFound。
	if _, err = NewDialogueUsecase(&fakeDialogueRepo{}).MainlineLeaf(ctx, auth, "t"); !errors.Is(err, ErrDialogueNodeNotFound) {
		t.Fatalf("empty tree err = %v, want ErrDialogueNodeNotFound", err)
	}
	// 全孤儿树（无根节点，存储异常）fail-closed 拒绝。
	orphan := NewDialogueUsecase(&fakeDialogueRepo{nodes: []*DialogueNode{q("t", "n1", "ghost", 1, true)}})
	if _, err = orphan.MainlineLeaf(ctx, auth, "t"); !errors.Is(err, ErrDialogueNodeNotFound) {
		t.Fatalf("orphan tree err = %v, want ErrDialogueNodeNotFound", err)
	}
}

// failingDialogueRepo 在替身上注入 ListThread 失败，供仓储错误透传断言。
type failingDialogueRepo struct {
	fakeDialogueRepo
	listErr error
}

func (f *failingDialogueRepo) ListThread(_ context.Context, _ Identity, _ string) ([]*DialogueNode, error) {
	return nil, f.listErr
}

func TestDialogueMainlineFilterKeys_empty_tree_returns_empty_set(t *testing.T) {
	keys, err := DialogueMainlineFilterKeys("grape-agent", nil)
	if err != nil || len(keys) != 0 {
		t.Fatalf("keys = %v err = %v, want empty set <nil>", keys, err)
	}
}

func TestDialogueMainlineFilterKeys_single_root_question(t *testing.T) {
	keys, err := DialogueMainlineFilterKeys("grape-agent", []*DialogueNode{q("t", "n1", "", 1, true)})
	if err != nil {
		t.Fatalf("filter keys: %v", err)
	}
	if len(keys) != 1 || !keys["grape-agent/n1"] {
		t.Fatalf("keys = %v, want only grape-agent/n1", keys)
	}
}

func TestDialogueMainlineFilterKeys_collects_all_mainline_questions(t *testing.T) {
	// 多轮链 n1 → a1 → n2 → a2 → n3：每个提问一个 key，途经 A 行的链段
	// 与 DialogueFilterKey 同形。
	nodes := []*DialogueNode{
		q("t", "n1", "", 1, true),
		a("t", "a1", "n1", "r1"),
		q("t", "n2", "a1", 1, true),
		a("t", "a2", "n2", "r2"),
		q("t", "n3", "a2", 1, true),
	}
	keys, err := DialogueMainlineFilterKeys("grape-agent", nodes)
	if err != nil {
		t.Fatalf("filter keys: %v", err)
	}
	want := []string{
		"grape-agent/n1",
		"grape-agent/n1/a1/n2",
		"grape-agent/n1/a1/n2/a2/n3",
	}
	if len(keys) != len(want) {
		t.Fatalf("keys = %v, want %d entries", keys, len(want))
	}
	for _, k := range want {
		if !keys[k] {
			t.Fatalf("keys = %v, want %s present", keys, k)
		}
	}
}

func TestDialogueMainlineFilterKeys_ignores_off_mainline_questions(t *testing.T) {
	// 被切出主线的轮次不产生 key：可见性只沿主线判定。
	nodes := []*DialogueNode{
		q("t", "n1", "", 1, true),
		a("t", "a1", "n1", "r0"),
		q("t", "n2", "a1", 1, false),
		q("t", "n2x", "a1", 2, true),
	}
	keys, err := DialogueMainlineFilterKeys("grape-agent", nodes)
	if err != nil {
		t.Fatalf("filter keys: %v", err)
	}
	if len(keys) != 2 || !keys["grape-agent/n1"] || !keys["grape-agent/n1/a1/n2x"] {
		t.Fatalf("keys = %v, want mainline questions only", keys)
	}
}

func TestDialogueMainlineFilterKeys_orphan_tree_yields_empty_set(t *testing.T) {
	// 父链不达根的孤儿树主线为空：无主线提问即空集（分支维度关闭）。
	nodes := []*DialogueNode{q("t", "n1", "ghost", 1, true)}
	keys, err := DialogueMainlineFilterKeys("grape-agent", nodes)
	if err != nil || len(keys) != 0 {
		t.Fatalf("keys = %v err = %v, want empty set <nil>", keys, err)
	}
}

func TestDialogueUsecase_mainline_filter_keys_empty_thread_returns_empty_set(t *testing.T) {
	uc := NewDialogueUsecase(&fakeDialogueRepo{})
	keys, err := uc.MainlineFilterKeys(context.Background(), Identity{TenantID: "t-1", UserID: 7}, "grape-agent", "t")
	if err != nil || len(keys) != 0 {
		t.Fatalf("keys = %v err = %v, want empty set <nil>", keys, err)
	}
}

func TestDialogueUsecase_mainline_filter_keys_validates_arguments(t *testing.T) {
	uc := NewDialogueUsecase(&fakeDialogueRepo{})
	auth := Identity{TenantID: "t-1", UserID: 7}
	if _, err := uc.MainlineFilterKeys(context.Background(), auth, "", "t"); err != ErrDialogueInvalidArgument {
		t.Fatalf("empty app err = %v, want ErrDialogueInvalidArgument", err)
	}
	if _, err := uc.MainlineFilterKeys(context.Background(), auth, "grape-agent", ""); err != ErrDialogueInvalidArgument {
		t.Fatalf("empty thread err = %v, want ErrDialogueInvalidArgument", err)
	}
}

func TestDialogueUsecase_mainline_filter_keys_leaf_matches_mainline_filter_key(t *testing.T) {
	// 叶提问的 key 与既有 MainlineFilterKey 逐字节一致（复用同一构造出口）。
	uc := NewDialogueUsecase(&fakeDialogueRepo{nodes: []*DialogueNode{
		q("t", "n1", "", 1, true),
		a("t", "a1", "n1", "r0"),
		q("t", "n2", "a1", 1, true),
	}})
	auth := Identity{TenantID: "t-1", UserID: 7}
	ctx := context.Background()
	leaf, err := uc.MainlineFilterKey(ctx, auth, "grape-agent", "t")
	if err != nil {
		t.Fatalf("mainline filter key: %v", err)
	}
	keys, err := uc.MainlineFilterKeys(ctx, auth, "grape-agent", "t")
	if err != nil {
		t.Fatalf("mainline filter keys: %v", err)
	}
	if len(keys) != 2 || !keys[leaf] {
		t.Fatalf("keys = %v, want leaf key %s among them", keys, leaf)
	}
}

func TestDialogueUsecase_mainline_filter_keys_propagates_repo_error(t *testing.T) {
	listErr := errors.New("list thread failed")
	uc := NewDialogueUsecase(&failingDialogueRepo{listErr: listErr})
	_, err := uc.MainlineFilterKeys(context.Background(), Identity{TenantID: "t-1", UserID: 7}, "grape-agent", "t")
	if err != listErr {
		t.Fatalf("err = %v, want repo error propagated", err)
	}
}
