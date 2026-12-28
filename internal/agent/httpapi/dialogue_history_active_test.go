package httpapi

// 在途运行恢复路径的 handler 级端到端测试：以真实框架 runner（内置快照
// 跟流关闭，与 stack.go 装配的专用快照器同口径）+ 真实内存会话存储驱动
// /dialogue/history，固化三种请求形态的输出形状——
//
//  1. follow 缺省且运行在途（已锚定进主线 A 行，经在途归属门控放行）：
//     一次性快照恰好三帧（合成 RUN_STARTED →
//     MESSAGES_SNAPSHOT → 合成 RUN_FINISHED），快照收编在途消息并物化部
//     分内容（reduce finalizePartial 在折叠收尾写入累积增量），不透传任
//     何跟流事件，随即关流。
//  2. follow=true 且运行已收口：与一次性快照同形，快照后立即关流。
//  3. follow=true 且运行在途：快照排除在途运行自身消息、保留这一轮的
//     用户消息；合成终态抑制；跟流自真实 RUN_STARTED 起整轮重放（运行
//     开始后到基线读取前已落库的增量与基线后增量各恰好一次），以真实
//     终态收尾。
//  4. 一次性快照且承接轮的续跑已收口：续跑段（换 runId、锚不进 A 行）
//     的消息按工具调用关联归属进主线快照，与承接轮一并可见。
//
// 重放与后续轮询全部出自 followRun 的条数基线轮询（专用快照器不产生任
// 何跟流段），输出不重叠不遗漏。本文件不装配中继（relay 传 nil）：跟流
// 走的是未命中时的查库回落路径；中继命中路径见 dialogue_history_relay_test.go。

import (
	"context"
	"errors"
	nethttp "net/http"
	"net/http/httptest"
	"strings"
	"sync"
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
// 测试以显式值保证在途检测的陈旧界限与跟流基线语义成立）。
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

// historySnapshotter 构造与 stack.go 装配同口径的专用快照器：真实框架
// runner、内置跟流强制关闭（快照流止于合成终态），轮询间隔缩短到测试
// 尺度（关闭跟流后仅影响通道写出节奏，不影响形状）。
func historySnapshotter(t *testing.T, sessSvc *inmemory.SessionService) MessagesSnapshotter {
	t.Helper()
	snapshotter := aguirunner.New(snapshotOnlyRunner{},
		aguirunner.WithAppName("grape-agent"),
		aguirunner.WithSessionService(sessSvc),
		aguirunner.WithUserIDResolver(func(ctx context.Context, _ *adapter.RunAgentInput) (string, error) {
			return identity.UserKeyFromContext(ctx)
		}),
		aguirunner.WithFlushInterval(20*time.Millisecond),
		aguirunner.WithMessagesSnapshotFollowEnabled(false),
	)
	snap, ok := snapshotter.(MessagesSnapshotter)
	if !ok {
		t.Fatal("framework runner does not implement MessagesSnapshot")
	}
	return snap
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

// snapshotFrameOf 返回响应体中第一条 MESSAGES_SNAPSHOT 帧。
func snapshotFrameOf(t *testing.T, body string) string {
	t.Helper()
	for _, frame := range sseDataFrames(body) {
		if strings.Contains(frame, "MESSAGES_SNAPSHOT") {
			return frame
		}
	}
	t.Fatalf("no MESSAGES_SNAPSHOT frame in body: %s", body)
	return ""
}

// errClientGone 是写失败注入的错误（模拟客户端断开）。
var errClientGone = errors.New("dialogue history test: client disconnected")

// syncSSERecorder 是带互斥的 SSE 响应记录器：handler 在后台 goroutine 持
// 续写出时，测试侧读取已写出的部分响应体必须经同一把锁——
// httptest.ResponseRecorder 自身无同步，并发读写即数据竞争。failAt 非 0
// 时自第 failAt 次 Write 起返回错误（模拟客户端断开）。
type syncSSERecorder struct {
	mu     sync.Mutex
	rec    *httptest.ResponseRecorder
	writes int
	failAt int
}

func newSyncSSERecorder() *syncSSERecorder {
	return &syncSSERecorder{rec: httptest.NewRecorder()}
}

func (r *syncSSERecorder) Header() nethttp.Header {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rec.Header()
}

func (r *syncSSERecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writes++
	if r.failAt > 0 && r.writes >= r.failAt {
		return 0, errClientGone
	}
	return r.rec.Write(p)
}

func (r *syncSSERecorder) WriteHeader(code int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rec.WriteHeader(code)
}

func (r *syncSSERecorder) Flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rec.Flush()
}

// body 返回已写出的响应体快照（同一临界区内读取）。
func (r *syncSSERecorder) body() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rec.Body.String()
}

// awaitBodyContains 轮询等待响应体出现目标片段（后台驱动写出即返回，
// 守门 5 秒）。
func (r *syncSSERecorder) awaitBodyContains(t *testing.T, substr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(r.body(), substr) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("response body missing %q within 5s: %s", substr, r.body())
}

// waitBodyContains 轮询等待响应体出现目标片段（快照帧写出即本次读取完
// 成、跟流条数基线已落定）。
func waitBodyContains(t *testing.T, rec *syncSSERecorder, substr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(rec.body(), substr) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("response body missing %q within %s: %s", substr, timeout, rec.body())
}

// awaitHandler 等待 handler 结束（一次性形态必须自行关流，不挂到跟流
// 超时）。
func awaitHandler(t *testing.T, done <-chan struct{}, rec *syncSSERecorder, timeout time.Duration) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatalf("handler did not finish within timeout, body so far: %s", rec.body())
	}
}

// seedActiveRun 追加在途运行的 track 种子：这一轮的用户消息、RUN_STARTED
// 与其开始后已落库的部分输出。用户消息 CustomEvent 按 reduce 校验形态构
// 造（role 必须为 user）。
func seedActiveRun(t *testing.T, ctx context.Context, sessSvc *inmemory.SessionService, sess *session.Session, base time.Time) {
	t.Helper()
	appendTrack(t, ctx, sessSvc, sess, base,
		aguievents.NewCustomEvent("trpc-agent-go.user_message", aguievents.WithValue(struct {
			ID      string `json:"id"`
			Role    string `json:"role"`
			Content string `json:"content"`
		}{ID: "u-live", Role: "user", Content: "续写这轮回答"})),
		aguievents.NewRunStartedEvent("th", "run-live"),
		aguievents.NewTextMessageStartEvent("m-live", aguievents.WithRole("assistant")),
		aguievents.NewTextMessageContentEvent("m-live", "刷新前输出段"),
	)
}

// dialogueHistoryRequest 构造带身份的 POST /dialogue/history 请求。
func dialogueHistoryRequest(t *testing.T, auth biz.Identity, body string) *nethttp.Request {
	t.Helper()
	req := httptest.NewRequest(nethttp.MethodPost, "/v1/agent/dialogue/history", strings.NewReader(body))
	return req.WithContext(biz.WithIdentity(req.Context(), auth))
}

func TestDialogueHistoryInflightRunWithoutFollowStopsAtSyntheticTerminal(t *testing.T) {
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
	seedActiveRun(t, ctx, sessSvc, sess, time.Now().UTC().Add(-time.Minute))

	// followTTL 取 5 分钟：陈旧界限以它为窗，一分钟前的种子必须仍在窗内
	// （在途检测成立）。树把在途这一轮的 A 行列进主线（anchor hook 在
	// RUN_STARTED 落 track 后即锚定，生产常态）——在途归属门控据此放行，
	// 一次性快照收编在途消息；无锚定证据的窗口形态见
	// dialogue_history_crossbranch_test.go。
	h, err := NewDialogue(biz.NewDialogueUsecase(&activeRunRepo{nodes: []*biz.DialogueNode{
		{NodeID: "q1", Kind: biz.DialogueNodeKindQuestion},
		{NodeID: "a1", ParentID: "q1", Kind: biz.DialogueNodeKindAnswer, RunID: "run-1"},
		{NodeID: "q2", ParentID: "a1", Kind: biz.DialogueNodeKindQuestion},
		{NodeID: "a2", ParentID: "q2", Kind: biz.DialogueNodeKindAnswer, RunID: "run-live"},
	}}), sessSvc, historySnapshotter(t, sessSvc), "grape-agent", 5*time.Minute, nil)
	if err != nil {
		t.Fatalf("build dialogue handler: %v", err)
	}

	req := dialogueHistoryRequest(t, auth, `{"threadId":"th"}`)
	rec := newSyncSSERecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()
	awaitHandler(t, done, rec, 5*time.Second)

	body := rec.body()
	// 一次性形态恰好三帧：合成 RUN_STARTED、MESSAGES_SNAPSHOT、合成终态。
	frames := sseDataFrames(body)
	if len(frames) != 3 {
		t.Fatalf("data frames = %d, want 3 (snapshot only, no follow): %s", len(frames), body)
	}
	if !strings.Contains(frames[0], `"type":"RUN_STARTED"`) || !strings.Contains(frames[0], `"runId":"dialogue-history"`) {
		t.Fatalf("first frame is not the synthetic RUN_STARTED: %s", frames[0])
	}
	if !strings.Contains(frames[2], `"type":"RUN_FINISHED"`) || !strings.Contains(frames[2], `"runId":"dialogue-history"`) {
		t.Fatalf("last frame is not the synthetic RUN_FINISHED: %s", frames[2])
	}

	// 快照收编在途消息并物化部分内容（reduce finalizePartial）。
	snapshotFrame := snapshotFrameOf(t, body)
	if !strings.Contains(snapshotFrame, "m-live") {
		t.Fatalf("snapshot frame missing inflight message id: %s", snapshotFrame)
	}
	if !strings.Contains(snapshotFrame, "刷新前输出段") {
		t.Fatalf("snapshot frame missing partial content (finalizePartial): %s", snapshotFrame)
	}
	// 已落库增量只经快照出现一次，不透传任何跟流事件；真实终态不出现。
	if got := strings.Count(body, "刷新前输出段"); got != 1 {
		t.Fatalf("inflight content occurrences = %d, want 1 (snapshot only)", got)
	}
	if got := strings.Count(body, `"type":"RUN_FINISHED"`); got != 1 {
		t.Fatalf("RUN_FINISHED frames = %d, want 1 (synthetic only)", got)
	}
}

func TestDialogueHistoryFollowWithoutActiveRunStopsAtSyntheticTerminal(t *testing.T) {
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
	// 已收口的一轮主线运行：终态已落，follow=true 不得进入跟流。用户消
	// 息按 reduce 校验形态构造（role 必须为 user、content 必须可解析）。
	appendTrack(t, ctx, sessSvc, sess, time.Now().UTC().Add(-time.Minute),
		aguievents.NewCustomEvent("trpc-agent-go.user_message", aguievents.WithValue(struct {
			ID      string `json:"id"`
			Role    string `json:"role"`
			Content string `json:"content"`
		}{ID: "u-old", Role: "user", Content: "上一轮提问"})),
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewTextMessageStartEvent("m-old", aguievents.WithRole("assistant")),
		aguievents.NewTextMessageContentEvent("m-old", "已收口回答"),
		aguievents.NewRunFinishedEvent("th", "run-1"),
	)

	h, err := NewDialogue(biz.NewDialogueUsecase(&activeRunRepo{nodes: []*biz.DialogueNode{
		{NodeID: "q1", Kind: biz.DialogueNodeKindQuestion},
		{NodeID: "a1", ParentID: "q1", Kind: biz.DialogueNodeKindAnswer, RunID: "run-1"},
	}}), sessSvc, historySnapshotter(t, sessSvc), "grape-agent", 2*time.Second, nil)
	if err != nil {
		t.Fatalf("build dialogue handler: %v", err)
	}

	req := dialogueHistoryRequest(t, auth, `{"threadId":"th","follow":true}`)
	rec := newSyncSSERecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()
	awaitHandler(t, done, rec, 5*time.Second)

	body := rec.body()
	// 无在途运行：与一次性快照同形，恰好三帧后关流。
	frames := sseDataFrames(body)
	if len(frames) != 3 {
		t.Fatalf("data frames = %d, want 3 (one-shot shape): %s", len(frames), body)
	}
	snapshotFrame := snapshotFrameOf(t, body)
	if !strings.Contains(snapshotFrame, "u-old") || !strings.Contains(snapshotFrame, "m-old") {
		t.Fatalf("snapshot frame missing settled round messages: %s", snapshotFrame)
	}
	if got := strings.Count(body, "已收口回答"); got != 1 {
		t.Fatalf("settled content occurrences = %d, want 1 (snapshot only)", got)
	}
	// 终态只有合成一条，真实运行的起止事件不外发。
	if got := strings.Count(body, `"type":"RUN_FINISHED"`); got != 1 {
		t.Fatalf("RUN_FINISHED frames = %d, want 1 (synthetic only)", got)
	}
	if strings.Contains(body, `"runId":"run-1"`) {
		t.Fatalf("real run events leaked into body:\n%s", body)
	}
}

func TestDialogueHistoryFollowWithActiveRunReplaysWholeRunOnce(t *testing.T) {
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
	seedActiveRun(t, ctx, sessSvc, sess, time.Now().UTC().Add(-time.Minute))

	// followTTL 取 5 分钟：陈旧界限以它为窗（一分钟前的种子须在窗内），
	// 跟流也在其内收束（终态由追加的 RUN_FINISHED 提供）。树把在途这一轮
	// 的 A 行也列进主线（anchor hook 在 RUN_STARTED 落 track 后即锚定，
	// 生产中途重连时常态如此），验证快照仍排除在途运行自身的消息。
	h, err := NewDialogue(biz.NewDialogueUsecase(&activeRunRepo{nodes: []*biz.DialogueNode{
		{NodeID: "q1", Kind: biz.DialogueNodeKindQuestion},
		{NodeID: "a1", ParentID: "q1", Kind: biz.DialogueNodeKindAnswer, RunID: "run-1"},
		{NodeID: "a2", ParentID: "a1", Kind: biz.DialogueNodeKindAnswer, RunID: "run-live"},
	}}), sessSvc, historySnapshotter(t, sessSvc), "grape-agent", 5*time.Minute, nil)
	if err != nil {
		t.Fatalf("build dialogue handler: %v", err)
	}

	req := dialogueHistoryRequest(t, auth, `{"threadId":"th","follow":true}`)
	rec := newSyncSSERecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()

	// 快照帧出现后再追加基线后增量与终态：保证追加事件必然只经「基线
	// 后」路径转发。
	waitBodyContains(t, rec, "MESSAGES_SNAPSHOT", 5*time.Second)
	appendTrack(t, ctx, sessSvc, sess, time.Now().UTC(),
		aguievents.NewTextMessageContentEvent("m-live", "恢复后增量甲"),
		aguievents.NewTextMessageContentEvent("m-live", "恢复后增量乙"),
		aguievents.NewRunFinishedEvent("th", "run-live"),
	)
	awaitHandler(t, done, rec, 15*time.Second)

	body := rec.body()

	// 快照面：在途运行自身的消息不入快照，这一轮的用户消息保留。
	snapshotFrame := snapshotFrameOf(t, body)
	if strings.Contains(snapshotFrame, "m-live") {
		t.Fatalf("snapshot frame must not contain inflight run messages: %s", snapshotFrame)
	}
	if !strings.Contains(snapshotFrame, "u-live") {
		t.Fatalf("snapshot frame missing inflight round user message: %s", snapshotFrame)
	}

	// 起止面：合成 RUN_STARTED 一条、真实 RUN_STARTED 恰好一条；合成终
	// 态抑制，真实 RUN_FINISHED 恰好一条。
	if got := strings.Count(body, `"type":"RUN_STARTED"`); got != 2 {
		t.Fatalf("RUN_STARTED frames = %d, want 2 (synthetic + real)\n%s", got, body)
	}
	if got := strings.Count(body, `"type":"RUN_FINISHED"`); got != 1 {
		t.Fatalf("RUN_FINISHED frames = %d, want 1 (real run only)\n%s", got, body)
	}
	terminalFrame := ""
	for _, frame := range sseDataFrames(body) {
		if strings.Contains(frame, `"type":"RUN_FINISHED"`) {
			terminalFrame = frame
			break
		}
	}
	if !strings.Contains(terminalFrame, `"runId":"run-live"`) {
		t.Fatalf("terminal frame is not the real run's RUN_FINISHED:\n%s", body)
	}
	if got := strings.Count(body, `"runId":"dialogue-history"`); got != 1 {
		t.Fatalf("synthetic runId occurrences = %d, want 1 (RUN_STARTED only, terminal suppressed)\n%s", got, body)
	}

	// 重放面：运行开始后到基线读取前已落库的增量恰好一次（跟流整轮重
	// 放，快照已排除）；基线之后追加的增量恰好一次（同读衔接，不重叠
	// 不遗漏）。
	if got := strings.Count(body, "刷新前输出段"); got != 1 {
		t.Fatalf("pre-baseline delta occurrences = %d, want 1 (follow replay)\n%s", got, body)
	}
	for _, delta := range []string{"恢复后增量甲", "恢复后增量乙"} {
		if got := strings.Count(body, delta); got != 1 {
			t.Fatalf("post-baseline delta %q forwarded %d times, want 1\n%s", delta, got, body)
		}
	}
}

// TestDialogueHistorySnapshotIncludesResumedRoundAfterOrphanConfirmation 验
// 证续跑归属的端到端形态：孤儿确认的续跑运行（换 runId、锚不进 A 行）
// 收口后，一次性快照把续跑段的消息（工具结果与文本）与承接轮一并收进
// 主线视图——续跑产出不再从主线消失。track 按真实形态构造：R1 段工具
// 调用无结果、无终态（待确认期间进程重启）；R2 段 RUN_STARTED 后紧跟
// 工具结果（toolCallId 即 R1 段的调用 ID），由框架 reduce 折叠出完整
// 快照（跨段配对经真实 runner 验证）。
func TestDialogueHistorySnapshotIncludesResumedRoundAfterOrphanConfirmation(t *testing.T) {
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
	appendTrack(t, ctx, sessSvc, sess, time.Now().UTC().Add(-time.Minute),
		// R1 段：提问、锚定的主线运行与待确认工具调用，无终态。
		aguievents.NewCustomEvent("trpc-agent-go.user_message", aguievents.WithValue(struct {
			ID      string `json:"id"`
			Role    string `json:"role"`
			Content string `json:"content"`
		}{ID: "u-1", Role: "user", Content: "触发需要确认的工具调用"})),
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewTextMessageStartEvent("m-1", aguievents.WithRole("assistant")),
		aguievents.NewTextMessageContentEvent("m-1", "中断前输出"),
		aguievents.NewTextMessageEndEvent("m-1"),
		aguievents.NewToolCallStartEvent("call-1", "request_approval", aguievents.WithParentMessageID("m-1")),
		aguievents.NewToolCallArgsEvent("call-1", `{}`),
		aguievents.NewToolCallEndEvent("call-1"),
		// R2 段：续跑真实形态——tool 角色输入先发 RUN_STARTED，紧接着原
		// 样 emit 工具结果，随后模型输出与终态。
		aguievents.NewRunStartedEvent("th", "run-resume"),
		aguievents.NewToolCallResultEvent("confirm-call-1", "call-1", `{"status":"approved"}`),
		aguievents.NewTextMessageStartEvent("m-resume", aguievents.WithRole("assistant")),
		aguievents.NewTextMessageContentEvent("m-resume", "续跑后的回答"),
		aguievents.NewTextMessageEndEvent("m-resume"),
		aguievents.NewRunFinishedEvent("th", "run-resume"),
	)

	// 树里 A 行锚定的是原始 runId：续跑的锚定撞部分唯一索引按幂等吞掉
	// （生产常态），run-resume 不出现在树内。
	h, err := NewDialogue(biz.NewDialogueUsecase(&activeRunRepo{nodes: []*biz.DialogueNode{
		{NodeID: "q1", Kind: biz.DialogueNodeKindQuestion},
		{NodeID: "a1", ParentID: "q1", Kind: biz.DialogueNodeKindAnswer, RunID: "run-1"},
	}}), sessSvc, historySnapshotter(t, sessSvc), "grape-agent", 5*time.Minute, nil)
	if err != nil {
		t.Fatalf("build dialogue handler: %v", err)
	}

	req := dialogueHistoryRequest(t, auth, `{"threadId":"th"}`)
	rec := newSyncSSERecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()
	awaitHandler(t, done, rec, 5*time.Second)

	body := rec.body()
	// 续跑已收口，无在途：一次性形态恰好三帧。
	frames := sseDataFrames(body)
	if len(frames) != 3 {
		t.Fatalf("data frames = %d, want 3 (snapshot only): %s", len(frames), body)
	}
	// 快照同时含承接轮与续跑段的消息：续跑段按工具调用归属进入主线视图，
	// 其文本消息 id 须在集合内。
	snapshotFrame := snapshotFrameOf(t, body)
	for _, want := range []string{"u-1", "m-1", "confirm-call-1", "m-resume"} {
		if !strings.Contains(snapshotFrame, want) {
			t.Fatalf("snapshot frame missing %s: %s", want, snapshotFrame)
		}
	}
	// 两段内容各恰好一次，不透传任何跟流事件；终态只有合成一条。
	for _, content := range []string{"中断前输出", "续跑后的回答"} {
		if got := strings.Count(body, content); got != 1 {
			t.Fatalf("content %q occurrences = %d, want 1 (snapshot only)", content, got)
		}
	}
	if got := strings.Count(body, `"type":"RUN_FINISHED"`); got != 1 {
		t.Fatalf("RUN_FINISHED frames = %d, want 1 (synthetic only)", got)
	}
}
