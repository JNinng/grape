package httpapi

// 已投递锚点归属与在途检测补一路的 handler 级端到端测试：任务唤醒轮
// （DeliverOnOpen 注入的 taskresult-* 运行）不锚进 A 行、没有续跑关联，
// 其历史可见性只经已投递锚点的分支 key 归属（三态：主线叶 key 命中并入、
// 切出后自然消失、带内消费跳过；无树整体跳过）；其跟流入口经在途检测补
// 一路（wakeRunID 优先、中继在途次之，均须过归属门控）。替身实现
// TaskReturner，track 与快照走真实内存会话存储与框架 runner（复用既有
// handler 级测试的桩与工具，同包）。

import (
	"context"
	"strings"
	"testing"
	"time"

	"grape/internal/agent/identity"
	"grape/internal/agent/relay"
	"grape/internal/biz"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

// strPtr 是测试里可空字符串字段的取指针小工具。
func strPtr(s string) *string { return &s }

// settledRoundEvents 构造一轮已收口运行的 track 事件（用户消息 + 文本输
// 出 + 终态），消息 ID 以运行 id 派生以便断言。
func settledRoundEvents(runID string) []aguievents.Event {
	return []aguievents.Event{
		aguievents.NewCustomEvent("trpc-agent-go.user_message", aguievents.WithValue(struct {
			ID      string `json:"id"`
			Role    string `json:"role"`
			Content string `json:"content"`
		}{ID: "u-" + runID, Role: "user", Content: "回答 " + runID})),
		aguievents.NewRunStartedEvent("th", runID),
		aguievents.NewTextMessageStartEvent("m-"+runID, aguievents.WithRole("assistant")),
		aguievents.NewTextMessageContentEvent("m-"+runID, "输出 "+runID),
		aguievents.NewRunFinishedEvent("th", runID),
	}
}

// deliveredReturn 构造一条已投递锚点（runID 即唤醒运行 id，branchKey 即
// 注入时刻的主线叶 key）。
func deliveredReturn(runID, branchKey string) *biz.TaskReturn {
	return &biz.TaskReturn{
		ParentSessionID:    "th",
		RunID:              "task-original",
		DeliveredRunID:     strPtr(runID),
		DeliveredBranchKey: strPtr(branchKey),
	}
}

// mainlineNodes 是单轮主线的固定树（run-1 锚定在 A 行）。
func mainlineNodes() []*biz.DialogueNode {
	return []*biz.DialogueNode{
		{NodeID: "q1", Kind: biz.DialogueNodeKindQuestion},
		{NodeID: "a1", ParentID: "q1", Kind: biz.DialogueNodeKindAnswer, RunID: "run-1"},
	}
}

// taskReturnDialogue 组装带内存会话存储、回送器替身与中继的端点装配物：
// 节点树为单轮主线（keys = {grape-agent/q1}），跟随 TTL 与既有 handler 级
// 测试同尺度。returns 可为 nil（未启用回送的对照形态）。
func taskReturnDialogue(t *testing.T, nodes []*biz.DialogueNode, sessSvc *inmemory.SessionService, returns TaskReturner, runRelay RunRelay) *Dialogue {
	t.Helper()
	h, err := NewDialogue(biz.NewDialogueUsecase(&activeRunRepo{nodes: nodes}), sessSvc,
		historySnapshotter(t, sessSvc), "grape-agent", 5*time.Minute, runRelay, WithTaskReturner(returns))
	if err != nil {
		t.Fatalf("build dialogue handler: %v", err)
	}
	return h
}

// taskReturnSessionSeed 建内存会话并按给定事件序列种 track（带显式时间
// 戳的基准时刻），返回会话供用例追加增量。
func taskReturnSessionSeed(t *testing.T, sessSvc *inmemory.SessionService, base time.Time, evs []aguievents.Event) *session.Session {
	t.Helper()
	auth := biz.Identity{TenantID: "tenant-a", UserID: 7}
	userKey, err := identity.EncodeUserKey(auth.TenantID, auth.UserID)
	if err != nil {
		t.Fatalf("encode user key: %v", err)
	}
	sess, err := sessSvc.CreateSession(context.Background(),
		session.Key{AppName: "grape-agent", UserID: userKey, SessionID: "th"}, nil)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if len(evs) > 0 {
		appendTrack(t, context.Background(), sessSvc, sess, base, evs...)
	}
	return sess
}

// runHistoryRequest 执行一次性 history 请求并等待关流，返回响应记录器。
func runHistoryRequest(t *testing.T, h *Dialogue, auth biz.Identity, body string) *syncSSERecorder {
	t.Helper()
	req := dialogueHistoryRequest(t, auth, body)
	rec := newSyncSSERecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()
	awaitHandler(t, done, rec, 5*time.Second)
	return rec
}

func TestDialogueHistory_deliveredAnchorOnMainline_snapshotIncludesWakeRun(t *testing.T) {
	auth := biz.Identity{TenantID: "tenant-a", UserID: 7}
	sessSvc := inmemory.NewSessionService()
	t.Cleanup(func() { _ = sessSvc.Close() })
	base := time.Now().UTC().Add(-time.Minute)
	sess := taskReturnSessionSeed(t, sessSvc, base, settledRoundEvents("run-1"))
	appendTrack(t, context.Background(), sessSvc, sess, base.Add(5*time.Second),
		settledRoundEvents("taskresult-w1")...)
	// 唤醒轮已投递且注入时刻的主线叶 key 恰为当前主线：归属并入，快照含
	// 唤醒轮消息。
	returns := &stubTaskReturns{delivered: []*biz.TaskReturn{deliveredReturn("taskresult-w1", "grape-agent/q1")}}
	h := taskReturnDialogue(t, mainlineNodes(), sessSvc, returns, nil)

	rec := runHistoryRequest(t, h, auth, `{"threadId":"th"}`)

	body := rec.body()
	if got := strings.Count(body, "输出 taskresult-w1"); got != 1 {
		t.Fatalf("wake round content occurrences = %d, want 1 (attributed into mainline snapshot)\n%s", got, body)
	}
	snapshotFrame := snapshotFrameOf(t, body)
	for _, want := range []string{"u-taskresult-w1", "m-taskresult-w1", "u-run-1", "m-run-1"} {
		if !strings.Contains(snapshotFrame, want) {
			t.Fatalf("snapshot frame missing %s: %s", want, snapshotFrame)
		}
	}
	// 唤醒轮已收口：无在途，一次性形态恰好三帧。
	if frames := sseDataFrames(body); len(frames) != 3 {
		t.Fatalf("data frames = %d, want 3 (one-shot shape): %s", len(frames), body)
	}
}

func TestDialogueHistory_deliveredAnchorOffMainline_snapshotExcludesWakeRun(t *testing.T) {
	auth := biz.Identity{TenantID: "tenant-a", UserID: 7}
	sessSvc := inmemory.NewSessionService()
	t.Cleanup(func() { _ = sessSvc.Close() })
	taskReturnSessionSeed(t, sessSvc, time.Now().UTC().Add(-time.Minute),
		settledRoundEvents("taskresult-w1"))
	// 注入时刻的叶 key 不在当前主线（切到兄弟分支后刷新）：该轮按 key 自
	// 然消失。
	returns := &stubTaskReturns{delivered: []*biz.TaskReturn{deliveredReturn("taskresult-w1", "grape-agent/q-other")}}
	h := taskReturnDialogue(t, mainlineNodes(), sessSvc, returns, nil)

	rec := runHistoryRequest(t, h, auth, `{"threadId":"th"}`)

	if strings.Contains(rec.body(), "taskresult-w1") {
		t.Fatalf("off-mainline wake round leaked into snapshot:\n%s", rec.body())
	}
}

func TestDialogueHistory_inBandReturnWithoutBranchKey_skipsAttribution(t *testing.T) {
	auth := biz.Identity{TenantID: "tenant-a", UserID: 7}
	sessSvc := inmemory.NewSessionService()
	t.Cleanup(func() { _ = sessSvc.Close() })
	taskReturnSessionSeed(t, sessSvc, time.Now().UTC().Add(-time.Minute),
		settledRoundEvents("taskresult-w1"))
	// 带内消费（DeliveredBranchKey 为 nil）没有唤醒轮，不参与历史归属。
	returns := &stubTaskReturns{delivered: []*biz.TaskReturn{{
		ParentSessionID: "th",
		RunID:           "task-original",
		DeliveredRunID:  strPtr("taskresult-w1"),
	}}}
	h := taskReturnDialogue(t, mainlineNodes(), sessSvc, returns, nil)

	rec := runHistoryRequest(t, h, auth, `{"threadId":"th"}`)

	if strings.Contains(rec.body(), "taskresult-w1") {
		t.Fatalf("in-band return attributed into snapshot:\n%s", rec.body())
	}
}

func TestDialogueHistory_withoutTree_skipsDeliveredReturns(t *testing.T) {
	auth := biz.Identity{TenantID: "tenant-a", UserID: 7}
	sessSvc := inmemory.NewSessionService()
	t.Cleanup(func() { _ = sessSvc.Close() })
	taskReturnSessionSeed(t, sessSvc, time.Now().UTC().Add(-time.Minute),
		settledRoundEvents("taskresult-w1"))
	// 无树（keys 空）没有分支维度：整体跳过，连 DeliveredReturns 都不询。
	returns := &stubTaskReturns{delivered: []*biz.TaskReturn{deliveredReturn("taskresult-w1", "grape-agent/q1")}}
	h := taskReturnDialogue(t, nil, sessSvc, returns, nil)

	rec := runHistoryRequest(t, h, auth, `{"threadId":"th"}`)

	if returns.deliveredGot != 0 {
		t.Fatalf("DeliveredReturns calls = %d, want 0 (empty mainline keys skips the whole merge)", returns.deliveredGot)
	}
	if strings.Contains(rec.body(), "taskresult-w1") {
		t.Fatalf("wake round leaked into a treeless thread's snapshot:\n%s", rec.body())
	}
}

func TestDialogueHistory_wakeRunWithoutTrackStart_followsImmediately(t *testing.T) {
	auth := biz.Identity{TenantID: "tenant-a", UserID: 7}
	sessSvc := inmemory.NewSessionService()
	t.Cleanup(func() { _ = sessSvc.Close() })
	sess := taskReturnSessionSeed(t, sessSvc, time.Now().UTC().Add(-time.Minute),
		settledRoundEvents("run-1"))
	// track 只落了已收口的 run-1：唤醒轮的 RUN_STARTED 异步落库尚未可见。
	returns := &stubTaskReturns{
		wakeRunID: "taskresult-w1",
		delivered: []*biz.TaskReturn{deliveredReturn("taskresult-w1", "grape-agent/q1")},
	}
	h := taskReturnDialogue(t, mainlineNodes(), sessSvc, returns, nil)

	req := dialogueHistoryRequest(t, auth, `{"threadId":"th","follow":true}`)
	rec := newSyncSSERecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()
	// 快照帧出现后追加唤醒轮事件：基线恰为追加前的 track 长度
	// （index == len(trackEvents)，重放段为空），其后事件经轮询增量到达。
	waitBodyContains(t, rec, "MESSAGES_SNAPSHOT", 5*time.Second)
	appendTrack(t, context.Background(), sessSvc, sess, time.Now().UTC(),
		aguievents.NewRunStartedEvent("th", "taskresult-w1"),
		aguievents.NewTextMessageContentEvent("m-live", "唤醒后增量"),
		aguievents.NewRunFinishedEvent("th", "taskresult-w1"),
	)
	awaitHandler(t, done, rec, 15*time.Second)

	body := rec.body()
	if returns.deliverCalls != 1 || returns.deliverThread != "th" {
		t.Fatalf("DeliverOnOpen calls = %d (thread %q), want exactly 1 on th", returns.deliverCalls, returns.deliverThread)
	}
	// 补一路命中：跟流目标为唤醒运行——其 runId 恰好出现在真实
	// RUN_STARTED 与真实终态两处（基线之后经增量转发，不存在的重放段一
	// 条也不多），唤醒后增量恰好一次。
	if got := strings.Count(body, `"runId":"taskresult-w1"`); got != 2 {
		t.Fatalf("wake runId occurrences = %d, want 2 (RUN_STARTED + RUN_FINISHED)\n%s", got, body)
	}
	if got := strings.Count(body, "唤醒后增量"); got != 1 {
		t.Fatalf("post-baseline delta occurrences = %d, want 1\n%s", got, body)
	}
}

func TestDialogueHistory_relayActiveWithAttribution_followsFromRelay(t *testing.T) {
	sessSvc := inmemory.NewSessionService()
	t.Cleanup(func() { _ = sessSvc.Close() })
	taskReturnSessionSeed(t, sessSvc, time.Now().UTC().Add(-time.Minute),
		settledRoundEvents("run-1"))
	// 中继里有唤醒轮的在途条目（RUN_STARTED 未落库），锚点已投递：补一路
	// 经中继命中，跟流整轮重放中继缓冲并以真实终态收口。
	runRelay := relay.New(nil)
	t.Cleanup(runRelay.Close)
	wake := []aguievents.Event{
		aguievents.NewRunStartedEvent("th", "taskresult-w2"),
		aguievents.NewTextMessageContentEvent("m-wake", "中继增量"),
		aguievents.NewRunFinishedEvent("th", "taskresult-w2"),
	}
	hh := runRelay.Begin(relayTestUserKey(t), "th", "taskresult-w2")
	for _, evt := range wake {
		hh.Publish(evt)
	}
	returns := &stubTaskReturns{delivered: []*biz.TaskReturn{deliveredReturn("taskresult-w2", "grape-agent/q1")}}
	h := taskReturnDialogue(t, mainlineNodes(), sessSvc, returns, runRelay)

	req := dialogueHistoryRequest(t, biz.Identity{TenantID: "tenant-a", UserID: 7}, `{"threadId":"th","follow":true}`)
	rec := newSyncSSERecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()
	awaitHandler(t, done, rec, 10*time.Second)

	body := rec.body()
	// 中继缓冲整轮重放：真实 RUN_STARTED、增量与真实终态各恰好一次。
	for _, want := range []string{`"runId":"taskresult-w2"`, "中继增量", `"type":"RUN_FINISHED"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("relay follow body missing %q:\n%s", want, body)
		}
	}
	if got := strings.Count(body, "中继增量"); got != 1 {
		t.Fatalf("relay delta occurrences = %d, want 1\n%s", got, body)
	}
	// 快照排除在途运行自身消息（快照读自会话存储，中继缓冲不在其内）。
	snapshotFrame := snapshotFrameOf(t, body)
	if strings.Contains(snapshotFrame, "taskresult-w2") {
		t.Fatalf("snapshot frame must not contain the relayed run:\n%s", snapshotFrame)
	}
}

func TestDialogueHistory_relayActiveWithoutAttribution_treatedAsNoInflight(t *testing.T) {
	sessSvc := inmemory.NewSessionService()
	t.Cleanup(func() { _ = sessSvc.Close() })
	taskReturnSessionSeed(t, sessSvc, time.Now().UTC().Add(-time.Minute),
		settledRoundEvents("run-1"))
	// returns 为 nil（未启用回送）+ 中继在途运行无归属证据（不在 runIDs）：
	// 按保守排除视同无在途，一次性快照收场——中继条目不成为可见性破口。
	runRelay := relay.New(nil)
	t.Cleanup(runRelay.Close)
	hh := runRelay.Begin(relayTestUserKey(t), "th", "run-x")
	hh.Publish(aguievents.NewRunStartedEvent("th", "run-x"))
	h := taskReturnDialogue(t, mainlineNodes(), sessSvc, nil, runRelay)

	rec := runHistoryRequest(t, h, biz.Identity{TenantID: "tenant-a", UserID: 7}, `{"threadId":"th"}`)

	frames := sseDataFrames(rec.body())
	if len(frames) != 3 {
		t.Fatalf("data frames = %d, want 3 (one-shot shape, relay hit must not start a follow)\n%s", len(frames), rec.body())
	}
	if strings.Contains(rec.body(), "run-x") {
		t.Fatalf("unattributed relayed run leaked into snapshot:\n%s", rec.body())
	}
}

func TestRunStartIndexOf_returnsIndexOfMatchingRunStarted(t *testing.T) {
	events := trackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-a"),
		aguievents.NewRunFinishedEvent("th", "run-a"),
		aguievents.NewRunStartedEvent("th", "run-b"),
	)
	if got := runStartIndexOf(events, "run-b"); got != 2 {
		t.Fatalf("runStartIndexOf(run-b) = %d, want 2", got)
	}
}

func TestRunStartIndexOf_missingRun_returnsEventCount(t *testing.T) {
	events := trackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-a"),
		aguievents.NewRunFinishedEvent("th", "run-a"),
	)
	if got := runStartIndexOf(events, "run-ghost"); got != len(events) {
		t.Fatalf("runStartIndexOf(run-ghost) = %d, want %d (poll-only baseline)", got, len(events))
	}
}
