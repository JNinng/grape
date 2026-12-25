package httpapi

// 在途运行恢复路径的 handler 级端到端测试：以真实框架 runner（内置快照
// 跟流开启，与 stack.go 装配同口径）+ 真实内存会话存储驱动
// /dialogue/history，把快照与跟流组装的当前线上形状固化为断言——
//
//  1. 快照面：在途消息随 MESSAGES_SNAPSHOT 物化部分内容（reduce
//     finalizePartial 在折叠收尾写入累积增量），基线前增量恰好出现
//     一次、只经快照，输出不丢失。
//  2. 重复面：基线之后的增量被两条跟流各转发一次——框架内置跟流
//     （writeSnapshot 消费至终态才返回）与 followRun（按请求时的条数
//     基线裸转发）。这是当前装配的实际缺陷：writeSnapshot 返回即运行
//     已终态，followRun 整段是重放。
//  3. 终态面：真实运行终态与合成快照终态各一条（前端据此区分收敛）。
//
// 修复方向（消解 2）：内置跟流开启时快照流已消费至终态，followRun 应
// 去除或改为「快照读取水位之后的增量」语义；修复落地后断言 2 的期望
// 随实现改写为恰好一次。

import (
	"context"
	"errors"
	nethttp "net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	aguirunner "trpc.group/trpc-go/trpc-agent-go/server/agui/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"

	"grape/internal/agent/identity"
	"grape/internal/biz"
)

// snapshotOnlyRunner 是 runner.Runner 的最小桩：快照路径不触内层运行，
// 仅满足框架构造期的非空校验。
type snapshotOnlyRunner struct{}

func (snapshotOnlyRunner) Run(context.Context, string, string, model.Message, ...agent.RunOption) (<-chan *event.Event, error) {
	return nil, errors.New("run is not exercised by snapshot tests")
}

func (snapshotOnlyRunner) Close() error { return nil }

// activeRunRepo 是只承载一棵固定树的 DialogueRepo 内存替身：本文件只走
// Tree/ListThread 读取路径，其余方法按不可达桩返回。
type activeRunRepo struct{ nodes []*biz.DialogueNode }

func (r *activeRunRepo) CreateQuestion(context.Context, biz.Identity, *biz.DialogueNode, string) error {
	return nil
}

func (r *activeRunRepo) SubmitAnswer(context.Context, biz.Identity, *biz.DialogueNode) error {
	return nil
}

func (r *activeRunRepo) FindNode(context.Context, biz.Identity, string) (*biz.DialogueNode, error) {
	return nil, biz.ErrDialogueNodeNotFound
}

func (r *activeRunRepo) ListThread(context.Context, biz.Identity, string) ([]*biz.DialogueNode, error) {
	return r.nodes, nil
}

func (r *activeRunRepo) ListThreads(context.Context, biz.Identity) ([]*biz.DialogueThread, error) {
	return nil, nil
}

func (r *activeRunRepo) ListThreadNames(context.Context, biz.Identity, []string) (map[string]string, error) {
	return map[string]string{}, nil
}

func (r *activeRunRepo) RenameThread(context.Context, biz.Identity, string, string) error {
	return biz.ErrDialogueThreadNotFound
}

func (r *activeRunRepo) SwitchMainline(context.Context, biz.Identity, string, string) error {
	return nil
}

// appendTrack 把事件按显式时间戳追加进会话 track（生产写入时间戳单调，
// 测试以显式值保证基线前/后事件对两条跟流的过滤语义都成立）。
func appendTrack(t *testing.T, ctx context.Context, sessSvc *inmemory.SessionService, sess *session.Session, base time.Time, evs ...aguievents.Event) {
	t.Helper()
	for i, evt := range evs {
		payload, err := evt.ToJSON()
		if err != nil {
			t.Fatalf("encode track event: %v", err)
		}
		err = sessSvc.AppendTrackEvent(ctx, sess, &session.TrackEvent{
			Track:     aguiTrackName,
			Payload:   payload,
			Timestamp: base.Add(time.Duration(i) * time.Second),
		})
		if err != nil {
			t.Fatalf("append track event: %v", err)
		}
	}
}

// sseDataFrames 抽出响应体全部 SSE data 帧。
func sseDataFrames(body string) []string {
	var frames []string
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "data: ") {
			frames = append(frames, strings.TrimPrefix(line, "data: "))
		}
	}
	return frames
}

// waitBodyContains 轮询等待响应体出现目标片段（快照帧写出即折叠读取
// 完成、内置跟流时间游标已定）。
func waitBodyContains(t *testing.T, rec *httptest.ResponseRecorder, substr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(rec.Body.String(), substr) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("response body missing %q within %s: %s", substr, timeout, rec.Body.String())
}

func TestDialogueHistoryActiveRunSnapshotFollowEndToEnd(t *testing.T) {
	ctx := context.Background()
	auth := biz.Identity{TenantID: "tenant-a", UserID: 7}
	userKey, err := identity.EncodeUserKey(auth.TenantID, auth.UserID)
	if err != nil {
		t.Fatalf("encode user key: %v", err)
	}

	sessSvc := inmemory.NewSessionService()
	key := session.Key{AppName: "grape-agent", UserID: userKey, SessionID: "th"}
	sess, err := sessSvc.CreateSession(ctx, key, nil)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	// 在途运行种子：基线前已落 track 的增量（随后断言其全程零转发）。
	// 用户消息 CustomEvent 按 reduce 校验形态构造（role 必须为 user）。
	seedBase := time.Now().UTC().Add(-time.Minute)
	appendTrack(t, ctx, sessSvc, sess, seedBase,
		aguievents.NewCustomEvent("trpc-agent-go.user_message", aguievents.WithValue(struct {
			ID      string `json:"id"`
			Role    string `json:"role"`
			Content string `json:"content"`
		}{ID: "u-live", Role: "user", Content: "续写这轮回答"})),
		aguievents.NewRunStartedEvent("th", "run-live"),
		aguievents.NewTextMessageStartEvent("m-live", aguievents.WithRole("assistant")),
		aguievents.NewTextMessageContentEvent("m-live", "刷新前输出段"),
	)

	// 快照器用真实框架 runner，跟流口径与 stack.go 装配一致（follow 开
	// 启、正 flush 间隔），只把轮询与上限缩短到测试尺度。
	snapshotter := aguirunner.New(snapshotOnlyRunner{},
		aguirunner.WithAppName("grape-agent"),
		aguirunner.WithSessionService(sessSvc),
		aguirunner.WithUserIDResolver(func(ctx context.Context, _ *adapter.RunAgentInput) (string, error) {
			return identity.UserKeyFromContext(ctx)
		}),
		aguirunner.WithFlushInterval(20*time.Millisecond),
		aguirunner.WithMessagesSnapshotFollowEnabled(true),
		aguirunner.WithMessagesSnapshotFollowMaxDuration(3*time.Second),
	)

	h, err := NewDialogue(biz.NewDialogueUsecase(&activeRunRepo{nodes: []*biz.DialogueNode{
		{NodeID: "q1", Kind: biz.DialogueNodeKindQuestion},
		{NodeID: "a1", ParentID: "q1", Kind: biz.DialogueNodeKindAnswer, RunID: "run-1"},
	}}), sessSvc, snapshotter, "grape-agent", 2*time.Second)
	if err != nil {
		t.Fatalf("build dialogue handler: %v", err)
	}

	req := httptest.NewRequest(nethttp.MethodPost, "/v1/agent/dialogue/history", strings.NewReader(`{"threadId":"th"}`))
	req = req.WithContext(biz.WithIdentity(req.Context(), auth))
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()

	// 快照帧出现后再追加基线后增量与终态：保证两条跟流的时间游标/条数
	// 基线都已落定，追加事件必然只经「基线后」路径转发。
	waitBodyContains(t, rec, "MESSAGES_SNAPSHOT", 5*time.Second)
	appendTrack(t, ctx, sessSvc, sess, seedBase.Add(time.Minute),
		aguievents.NewTextMessageContentEvent("m-live", "恢复后增量甲"),
		aguievents.NewTextMessageContentEvent("m-live", "恢复后增量乙"),
		aguievents.NewRunFinishedEvent("th", "run-live"),
	)

	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatalf("handler did not finish within timeout, body so far: %s", rec.Body.String())
	}

	body := rec.Body.String()
	snapshotFrame := ""
	for _, frame := range sseDataFrames(body) {
		if strings.Contains(frame, "MESSAGES_SNAPSHOT") {
			snapshotFrame = frame
			break
		}
	}

	// 快照收编在途消息并物化部分内容（reduce finalizePartial）：基线前
	// 增量恰好一次（只在快照里），输出不丢失。
	if snapshotFrame == "" {
		t.Fatalf("no MESSAGES_SNAPSHOT frame in body: %s", body)
	}
	if !strings.Contains(snapshotFrame, "m-live") {
		t.Fatalf("snapshot frame missing inflight message id: %s", snapshotFrame)
	}
	if !strings.Contains(snapshotFrame, "刷新前输出段") {
		t.Fatalf("snapshot frame missing partial content (finalizePartial): %s", snapshotFrame)
	}
	if got := strings.Count(body, "刷新前输出段"); got != 1 {
		t.Fatalf("pre-baseline delta occurrences = %d, want 1 (snapshot only, never forwarded)", got)
	}

	// 重复面：基线后增量被内置跟流与 followRun 各转发一次。
	for _, delta := range []string{"恢复后增量甲", "恢复后增量乙"} {
		if got := strings.Count(body, delta); got != 2 {
			t.Fatalf("post-baseline delta %q forwarded %d times, want 2 (builtin follow + followRun replay)", delta, got)
		}
	}

	// 终态面：真实运行终态与合成快照终态各一条。
	if got := strings.Count(body, `"type":"RUN_FINISHED"`); got != 2 {
		t.Fatalf("RUN_FINISHED frames = %d, want 2 (real run + synthesized snapshot)", got)
	}
	if got := strings.Count(body, `"runId":"run-live"`); got < 1 {
		t.Fatalf("real run terminal missing, body: %s", body)
	}
	if got := strings.Count(body, `"runId":"dialogue-history"`); got < 1 {
		t.Fatalf("synthesized snapshot terminal missing, body: %s", body)
	}
}
