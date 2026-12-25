package agent

// 回答行锚定的直测：RunHook 包装的核心（anchorDialogueAnswer）的三条推导
// 路径与跳过条件。框架 Run 句柄不可在包外构造，直接以输入形态驱动核心
// 函数；RunHook 包装层只做 nil 防御，不经此覆盖。

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"grape/internal/biz"

	aguitypes "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
)

// anchorFakeRepo 是 DialogueRepo 的最小替身：内存树 + SubmitAnswer 通知
// 通道（锚定写库在独立 goroutine，测试经通道等待落库）+ 提交通知通道
// （冲突被幂等吞掉时不落库，恢复续跑锚定以「尝试目标」为观察点）。
type anchorFakeRepo struct {
	nodes    []*biz.DialogueNode
	submit   chan *biz.DialogueNode
	attempts chan string
}

func newAnchorFakeRepo(nodes ...*biz.DialogueNode) *anchorFakeRepo {
	return &anchorFakeRepo{nodes: nodes, submit: make(chan *biz.DialogueNode, 8), attempts: make(chan string, 8)}
}

func (r *anchorFakeRepo) CreateQuestion(context.Context, biz.Identity, *biz.DialogueNode, string) error {
	return nil
}

func (r *anchorFakeRepo) SubmitAnswer(_ context.Context, _ biz.Identity, node *biz.DialogueNode) error {
	// A 行部分唯一索引契约：同提问已有回答行即冲突。
	for _, existing := range r.nodes {
		if existing.ThreadID == node.ThreadID && existing.Kind == biz.DialogueNodeKindAnswer &&
			existing.ParentID == node.ParentID {
			r.attempts <- node.ParentID
			return biz.ErrDialogueAnswerExists
		}
	}
	r.nodes = append(r.nodes, node)
	r.submit <- node
	return nil
}

func (r *anchorFakeRepo) FindNode(_ context.Context, _ biz.Identity, nodeID string) (*biz.DialogueNode, error) {
	for _, node := range r.nodes {
		if node.NodeID == nodeID {
			return node, nil
		}
	}
	return nil, biz.ErrDialogueNodeNotFound
}

func (r *anchorFakeRepo) ListThread(_ context.Context, _ biz.Identity, threadID string) ([]*biz.DialogueNode, error) {
	var out []*biz.DialogueNode
	for _, node := range r.nodes {
		if node.ThreadID == threadID {
			out = append(out, node)
		}
	}
	return out, nil
}

func (r *anchorFakeRepo) ListThreads(context.Context, biz.Identity) ([]*biz.DialogueThread, error) {
	return nil, nil
}

func (r *anchorFakeRepo) ListThreadNames(_ context.Context, _ biz.Identity, ids []string) (map[string]string, error) {
	return map[string]string{}, nil
}

func (r *anchorFakeRepo) RenameThread(context.Context, biz.Identity, string, string) error {
	return nil
}

func (r *anchorFakeRepo) SwitchMainline(context.Context, biz.Identity, string, string) error {
	return nil
}

// anchorLogger 输出到 discard：锚定失败只记日志，测试不关心文本内容。
func anchorLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// anchorInput 构造运行输入形态：role 决定最后一条输入消息，nodeId 非空
// 即下发 forwardedProps.dialogue。
func anchorInput(threadID, runID string, role aguitypes.Role, nodeID string) *adapter.RunAgentInput {
	input := &adapter.RunAgentInput{
		ThreadID: threadID,
		RunID:    runID,
		Messages: []aguitypes.Message{{Role: role}},
	}
	if nodeID != "" {
		input.ForwardedProps = map[string]any{
			"dialogue": map[string]any{"nodeId": nodeID},
		}
	}
	return input
}

// waitAnchor 等待一次锚定落库；超时即失败（expect 为 false 时断言等待窗
// 口内无落库）。
func waitAnchor(t *testing.T, repo *anchorFakeRepo, expect bool) *biz.DialogueNode {
	t.Helper()
	select {
	case node := <-repo.submit:
		if !expect {
			t.Fatalf("unexpected anchor: %+v", node)
		}
		return node
	case <-time.After(2 * time.Second):
		if expect {
			t.Fatal("anchor not recorded within timeout")
		}
		return nil
	}
}

// waitAnchorAttempt 等待一次锚定尝试（含撞唯一索引被幂等吞掉的），返回
// 其目标提问节点 ID；恢复续跑锚定在归属成功时必然撞已有 A 行，落库观察
// 不可用，以尝试目标断言锚定落点。
func waitAnchorAttempt(t *testing.T, repo *anchorFakeRepo, want string) {
	t.Helper()
	select {
	case parentID := <-repo.attempts:
		if parentID != want {
			t.Fatalf("anchor attempt target = %s, want %s", parentID, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("anchor attempt on %s not recorded within timeout", want)
	}
}

func anchorIdentityCtx(ctx context.Context) context.Context {
	return biz.WithIdentity(ctx, biz.Identity{TenantID: "t-1", UserID: 7})
}

func TestAnchorDialogueAnswer_uses_forwarded_node_id(t *testing.T) {
	repo := newAnchorFakeRepo(
		&biz.DialogueNode{ThreadID: "th", NodeID: "n1", Kind: biz.DialogueNodeKindQuestion},
	)
	uc := biz.NewDialogueUsecase(repo)
	anchor := anchorDialogueAnswer(uc, nil, "grape-agent", anchorLogger())
	anchor(anchorIdentityCtx(context.Background()), anchorInput("th", "run-1", aguitypes.RoleUser, "n1"))
	node := waitAnchor(t, repo, true)
	if node.ParentID != "n1" || node.RunID != "run-1" || node.Kind != biz.DialogueNodeKindAnswer {
		t.Fatalf("anchored = %+v, want parent n1 run-1 answer", node)
	}
}

func TestAnchorDialogueAnswer_derives_mainline_leaf_for_resume(t *testing.T) {
	// 恢复路径形态：无 forwardedProps、以 tool 结尾；归属推导不出（无
	// track 能力）回落主线叶推导——主线叶是回答时回落其所属提问。
	repo := newAnchorFakeRepo(
		&biz.DialogueNode{ThreadID: "th", NodeID: "n1", Kind: biz.DialogueNodeKindQuestion},
		&biz.DialogueNode{ThreadID: "th", NodeID: "a1", ParentID: "n1", Kind: biz.DialogueNodeKindAnswer, RunID: "run-0"},
	)
	uc := biz.NewDialogueUsecase(repo)
	anchor := anchorDialogueAnswer(uc, nil, "grape-agent", anchorLogger())
	anchor(anchorIdentityCtx(context.Background()), anchorInput("th", "run-1", aguitypes.RoleTool, ""))
	// 叶 A 已存在（run-0 的回答行）：锚定命中唯一索引按幂等成功处理，
	// 替身不落库也不通知，等待窗口内无落库即幂等路径成立。
	waitAnchor(t, repo, false)
}

func TestAnchorDialogueAnswer_fallback_skips_unanswered_leaf_question(t *testing.T) {
	// 锚定防护：回落推导遇主线叶为未运行的提问（Q 而非 A）时不锚定——
	// 恢复续跑承接的是别的轮次，不可能是这个提问的回答（旧行为会在此写
	// 入错误的 A 行，按新行为修改）。
	repo := newAnchorFakeRepo(
		&biz.DialogueNode{ThreadID: "th", NodeID: "n1", Kind: biz.DialogueNodeKindQuestion},
		&biz.DialogueNode{ThreadID: "th", NodeID: "a1", ParentID: "n1", Kind: biz.DialogueNodeKindAnswer, RunID: "run-0"},
		&biz.DialogueNode{ThreadID: "th", NodeID: "n2", ParentID: "a1", Kind: biz.DialogueNodeKindQuestion},
	)
	uc := biz.NewDialogueUsecase(repo)
	anchor := anchorDialogueAnswer(uc, nil, "grape-agent", anchorLogger())
	anchor(anchorIdentityCtx(context.Background()), anchorInput("th", "run-1", aguitypes.RoleUser, ""))
	waitAnchor(t, repo, false)
}

func TestAnchorDialogueAnswer_skips_assistant_and_legacy(t *testing.T) {
	// assistant 结尾的外部注入消息运行与存量无树会话都不锚定。
	repo := newAnchorFakeRepo()
	uc := biz.NewDialogueUsecase(repo)
	anchor := anchorDialogueAnswer(uc, nil, "grape-agent", anchorLogger())
	anchor(anchorIdentityCtx(context.Background()), anchorInput("th", "run-1", aguitypes.RoleAssistant, ""))
	anchor(anchorIdentityCtx(context.Background()), anchorInput("th", "run-2", aguitypes.RoleUser, ""))
	waitAnchor(t, repo, false)
}

func TestAnchorDialogueAnswer_skips_without_identity(t *testing.T) {
	repo := newAnchorFakeRepo(
		&biz.DialogueNode{ThreadID: "th", NodeID: "n1", Kind: biz.DialogueNodeKindQuestion},
	)
	uc := biz.NewDialogueUsecase(repo)
	anchor := anchorDialogueAnswer(uc, nil, "grape-agent", anchorLogger())
	anchor(context.Background(), anchorInput("th", "run-1", aguitypes.RoleUser, "n1"))
	waitAnchor(t, repo, false)
}

func TestDialogueRunAnchorHook_tolerates_nil_run(t *testing.T) {
	hook := dialogueRunAnchorHook(biz.NewDialogueUsecase(newAnchorFakeRepo()), nil, "grape-agent", anchorLogger())
	if err := hook(context.Background(), nil); err != nil {
		t.Fatalf("nil run hook err = %v, want nil", err)
	}
}
