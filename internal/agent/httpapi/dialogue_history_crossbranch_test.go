package httpapi

// 跨分支在途归属门控的 handler 级端到端测试：分支 A 的运行在途时切主线
// 到 B，/dialogue/history 不得把 A 的在途运行当作 B 的当前在途——一次
// 性快照不并入、follow 不重放不续播（缺陷「切主线后在途运行串进恢复视
// 图」的回归面）。在途检测读的是会话级 track，事件不携带分支 key，归属
// 从树反推；门控在 handleHistory 单点生效，一次性并入与跟流两路共用。
// 固化四种形态的输出形状——
//
//  1. 一次性快照（follow 缺省）：分支 A 的在途轮（已锚定在 A 支的 A 行）
//     整体不入 B 的主线视图——用户消息、消息 ID、已落库的部分输出都不
//     出现，恰好三帧后关流。
//  2. follow=true：门控视同无在途，与一次性快照同形收场（合成终态保
//     留），不进入跟流、不重放 A 的在途运行。
//  3. 切回分支 A（主线选择翻转，track 事件不变）：门控放行，跟流整轮
//     重放并续接到真实终态——门控只挡他支，不误伤本支的恢复场景。
//  4. 无锚定证据的在途运行（A 行未落库：锚定异步写未完成或失败的窗口
//     形态）：按保守排除的验收口径视同无在途——破口彻底封死，窗口内主
//     线新轮暂不可见，锚定落库后刷新即恢复。
//
// 四个用例共用一棵双分叉树与同一份 track 事件（主线切换只翻转 selected
// 标记），对比门控两侧的输出形状；复用 dialogue_history_active_test.go
// 的桩与工具（同包）。

import (
	"context"
	"strings"
	"testing"
	"time"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"

	"grape/internal/agent/identity"
	"grape/internal/biz"
)

// crossBranchNodes 构造「公共前缀轮 + 双分叉」的固定树：q2a/q2b 同属 a1
// 的分叉组，selectedB 决定主线落在哪支（真 = 分支 B，假 = 分支 A）。分
// 支 A 侧挂已锚定的在途轮（a3a 记 run-live，运行尚未收口）；分支 B 侧是
// 已收口的一轮。
func crossBranchNodes(selectedB bool) []*biz.DialogueNode {
	return []*biz.DialogueNode{
		{NodeID: "q1", Kind: biz.DialogueNodeKindQuestion},
		{NodeID: "a1", ParentID: "q1", Kind: biz.DialogueNodeKindAnswer, RunID: "run-1"},
		{NodeID: "q2a", ParentID: "a1", Kind: biz.DialogueNodeKindQuestion, SiblingOrder: 0, Selected: !selectedB},
		{NodeID: "a2a", ParentID: "q2a", Kind: biz.DialogueNodeKindAnswer, RunID: "run-a"},
		{NodeID: "q3a", ParentID: "a2a", Kind: biz.DialogueNodeKindQuestion},
		{NodeID: "a3a", ParentID: "q3a", Kind: biz.DialogueNodeKindAnswer, RunID: "run-live"},
		{NodeID: "q2b", ParentID: "a1", Kind: biz.DialogueNodeKindQuestion, SiblingOrder: 1, Selected: selectedB},
		{NodeID: "a2b", ParentID: "q2b", Kind: biz.DialogueNodeKindAnswer, RunID: "run-b"},
	}
}

// crossBranchUserMessage 构造用户消息的 track CustomEvent（reduce 校验形
// 态：role 必须为 user）。
func crossBranchUserMessage(id, content string) aguievents.Event {
	return aguievents.NewCustomEvent("trpc-agent-go.user_message", aguievents.WithValue(struct {
		ID      string `json:"id"`
		Role    string `json:"role"`
		Content string `json:"content"`
	}{ID: id, Role: "user", Content: content}))
}

// seedCrossBranchTrack 追加与该树匹配的 track 事件：公共前缀轮、分支 A
// 已收口轮、分支 B 已收口轮依次落库（会话级并发限制下，B 轮先于 A 的最
// 新一轮发起并收口），分支 A 的最新一轮已锚定（a3a）但仍在途——
// RUN_STARTED 与部分输出之后无终态。
func seedCrossBranchTrack(t *testing.T, ctx context.Context, sessSvc *inmemory.SessionService, sess *session.Session, base time.Time) {
	t.Helper()
	appendTrack(t, ctx, sessSvc, sess, base,
		// 公共前缀轮（两支共享）：提问与收口的回答。
		crossBranchUserMessage("u-1", "shared prefix question"),
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewTextMessageStartEvent("m-1", aguievents.WithRole("assistant")),
		aguievents.NewTextMessageContentEvent("m-1", "shared prefix answer"),
		aguievents.NewRunFinishedEvent("th", "run-1"),
		// 分支 A 已收口轮。
		crossBranchUserMessage("u-a", "branch A question"),
		aguievents.NewRunStartedEvent("th", "run-a"),
		aguievents.NewTextMessageStartEvent("m-a", aguievents.WithRole("assistant")),
		aguievents.NewTextMessageContentEvent("m-a", "branch A settled answer"),
		aguievents.NewRunFinishedEvent("th", "run-a"),
		// 分支 B 已收口轮（当前主线的一轮）。
		crossBranchUserMessage("u-b", "branch B question"),
		aguievents.NewRunStartedEvent("th", "run-b"),
		aguievents.NewTextMessageStartEvent("m-b", aguievents.WithRole("assistant")),
		aguievents.NewTextMessageContentEvent("m-b", "branch B answer"),
		aguievents.NewRunFinishedEvent("th", "run-b"),
		// 分支 A 在途轮：用户消息、RUN_STARTED 与部分输出，无终态。
		crossBranchUserMessage("u-live", "branch A live question"),
		aguievents.NewRunStartedEvent("th", "run-live"),
		aguievents.NewTextMessageStartEvent("m-live", aguievents.WithRole("assistant")),
		aguievents.NewTextMessageContentEvent("m-live", "branch A inflight delta"),
	)
}

// newCrossBranchHistory 构造接好双分叉树、track 与快照器的 handler。
func newCrossBranchHistory(t *testing.T, sessSvc *inmemory.SessionService, selectedB bool, followTTL time.Duration) *Dialogue {
	t.Helper()
	h, err := NewDialogue(biz.NewDialogueUsecase(&activeRunRepo{nodes: crossBranchNodes(selectedB)}),
		sessSvc, historySnapshotter(t, sessSvc), "grape-agent", followTTL, nil)
	if err != nil {
		t.Fatalf("build dialogue handler: %v", err)
	}
	return h
}

// assertMainlineOnlySnapshot 断言快照含主线（分支 B 视角）消息、分支 A
// 的在途轮整体不可见（用户消息、消息 ID、部分输出与运行事件帧都不出现）。
func assertMainlineOnlySnapshot(t *testing.T, body string) {
	t.Helper()
	snapshotFrame := snapshotFrameOf(t, body)
	for _, want := range []string{"u-1", "m-1", "u-b", "m-b"} {
		if !strings.Contains(snapshotFrame, want) {
			t.Fatalf("snapshot frame missing %s: %s", want, snapshotFrame)
		}
	}
	for _, banned := range []string{"u-live", "m-live", "branch A inflight delta", `"runId":"run-live"`} {
		if strings.Contains(body, banned) {
			t.Fatalf("cross-branch inflight %q leaked into body:\n%s", banned, body)
		}
	}
}

func TestDialogueHistoryCrossBranchInflightRunKeptOutOfOneShotSnapshot(t *testing.T) {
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
	seedCrossBranchTrack(t, ctx, sessSvc, sess, time.Now().UTC().Add(-time.Minute))
	h := newCrossBranchHistory(t, sessSvc, true, 2*time.Minute)

	req := dialogueHistoryRequest(t, auth, `{"threadId":"th"}`)
	rec := newSyncSSERecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()
	awaitHandler(t, done, rec, 5*time.Second)

	body := rec.body()
	// 分支 A 在途：门控视同无在途，一次性形态恰好三帧后关流。
	frames := sseDataFrames(body)
	if len(frames) != 3 {
		t.Fatalf("data frames = %d, want 3 (snapshot only): %s", len(frames), body)
	}
	assertMainlineOnlySnapshot(t, body)
	// 终态只有合成一条，分支 A 在途运行的起止事件不外发。
	if got := strings.Count(body, `"type":"RUN_FINISHED"`); got != 1 {
		t.Fatalf("RUN_FINISHED frames = %d, want 1 (synthetic only): %s", got, body)
	}
}

func TestDialogueHistoryCrossBranchInflightRunNotFollowedOnOtherBranch(t *testing.T) {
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
	seedCrossBranchTrack(t, ctx, sessSvc, sess, time.Now().UTC().Add(-time.Minute))
	// followTTL 远大于断言时限：门控失效（误入跟流）时 handler 挂到跟流
	// 超时，awaitHandler 必失败。
	h := newCrossBranchHistory(t, sessSvc, true, 2*time.Minute)

	req := dialogueHistoryRequest(t, auth, `{"threadId":"th","follow":true}`)
	rec := newSyncSSERecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()
	// 运行仍在途（track 无 run-live 终态）：handler 必须立即关流——跟流
	// 只属于主线在途运行，他支在途不跟。
	awaitHandler(t, done, rec, 5*time.Second)

	body := rec.body()
	// 与一次性快照同形：三帧、合成终态保留（不被抑制）。
	frames := sseDataFrames(body)
	if len(frames) != 3 {
		t.Fatalf("data frames = %d, want 3 (one-shot shape): %s", len(frames), body)
	}
	if got := strings.Count(body, `"type":"RUN_STARTED"`); got != 1 {
		t.Fatalf("RUN_STARTED frames = %d, want 1 (synthetic only, no replay): %s", got, body)
	}
	if got := strings.Count(body, `"type":"RUN_FINISHED"`); got != 1 {
		t.Fatalf("RUN_FINISHED frames = %d, want 1 (synthetic only): %s", got, body)
	}
	assertMainlineOnlySnapshot(t, body)
}

func TestDialogueHistoryCrossBranchInflightRunFollowsAfterSwitchBack(t *testing.T) {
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
	seedCrossBranchTrack(t, ctx, sessSvc, sess, time.Now().UTC().Add(-time.Minute))
	// 主线切回分支 A（仅翻转 selected）：在途运行已锚定进主线 A 行，门控
	// 放行，进入跟流恢复。
	h := newCrossBranchHistory(t, sessSvc, false, 5*time.Minute)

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
		aguievents.NewTextMessageContentEvent("m-live", "post-baseline delta one"),
		aguievents.NewTextMessageContentEvent("m-live", "post-baseline delta two"),
		aguievents.NewRunFinishedEvent("th", "run-live"),
	)
	awaitHandler(t, done, rec, 15*time.Second)

	body := rec.body()

	// 快照面：主线（分支 A）消息齐全——公共前缀轮、分支 A 已收口轮与在
	// 途这一轮的用户消息；分支 B 的轮次与在途运行自身消息不入快照。
	snapshotFrame := snapshotFrameOf(t, body)
	for _, want := range []string{"u-1", "m-1", "u-a", "m-a", "u-live"} {
		if !strings.Contains(snapshotFrame, want) {
			t.Fatalf("snapshot frame missing %s: %s", want, snapshotFrame)
		}
	}
	for _, banned := range []string{"u-b", "m-b", "branch B answer", "m-live"} {
		if strings.Contains(snapshotFrame, banned) {
			t.Fatalf("snapshot frame must not contain %s: %s", banned, snapshotFrame)
		}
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

	// 重放面：基线前已落库的部分输出恰好一次（跟流整轮重放，快照已排
	// 除）；基线之后追加的增量恰好一次（同读衔接，不重叠不遗漏）。
	if got := strings.Count(body, "branch A inflight delta"); got != 1 {
		t.Fatalf("pre-baseline delta occurrences = %d, want 1 (follow replay)\n%s", got, body)
	}
	for _, delta := range []string{"post-baseline delta one", "post-baseline delta two"} {
		if got := strings.Count(body, delta); got != 1 {
			t.Fatalf("post-baseline delta %q forwarded %d times, want 1\n%s", delta, got, body)
		}
	}
}

func TestDialogueHistoryInflightRunWithoutAnchorEvidenceTreatedAsNotMainline(t *testing.T) {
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
	// 在途运行无任何树证据：q2 已提问，A 行未落库（锚定异步写未完成的窗
	// 口、或锚定失败的形态）；track 末段在途且无承接关系可归属。
	appendTrack(t, ctx, sessSvc, sess, time.Now().UTC().Add(-time.Minute),
		crossBranchUserMessage("u-1", "settled question"),
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewTextMessageStartEvent("m-1", aguievents.WithRole("assistant")),
		aguievents.NewTextMessageContentEvent("m-1", "settled answer"),
		aguievents.NewRunFinishedEvent("th", "run-1"),
		crossBranchUserMessage("u-live", "live question"),
		aguievents.NewRunStartedEvent("th", "run-live"),
		aguievents.NewTextMessageStartEvent("m-live", aguievents.WithRole("assistant")),
		aguievents.NewTextMessageContentEvent("m-live", "inflight delta without anchor"),
	)

	h, err := NewDialogue(biz.NewDialogueUsecase(&activeRunRepo{nodes: []*biz.DialogueNode{
		{NodeID: "q1", Kind: biz.DialogueNodeKindQuestion},
		{NodeID: "a1", ParentID: "q1", Kind: biz.DialogueNodeKindAnswer, RunID: "run-1"},
		{NodeID: "q2", ParentID: "a1", Kind: biz.DialogueNodeKindQuestion},
	}}), sessSvc, historySnapshotter(t, sessSvc), "grape-agent", 2*time.Minute, nil)
	if err != nil {
		t.Fatalf("build dialogue handler: %v", err)
	}

	// follow=true 一次性验证门控两路：视同无在途即走一次性快照（合成终
	// 态保留、立即关流），不并入也不跟流。
	req := dialogueHistoryRequest(t, auth, `{"threadId":"th","follow":true}`)
	rec := newSyncSSERecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()
	awaitHandler(t, done, rec, 5*time.Second)

	body := rec.body()
	frames := sseDataFrames(body)
	if len(frames) != 3 {
		t.Fatalf("data frames = %d, want 3 (one-shot shape): %s", len(frames), body)
	}
	// 已收口主线轮可见；无锚定证据的在途轮整体不可见（保守排除）。
	snapshotFrame := snapshotFrameOf(t, body)
	for _, want := range []string{"u-1", "m-1"} {
		if !strings.Contains(snapshotFrame, want) {
			t.Fatalf("snapshot frame missing %s: %s", want, snapshotFrame)
		}
	}
	for _, banned := range []string{"u-live", "m-live", "inflight delta without anchor", `"runId":"run-live"`} {
		if strings.Contains(body, banned) {
			t.Fatalf("unanchored inflight %q leaked into body:\n%s", banned, body)
		}
	}
	if got := strings.Count(body, `"type":"RUN_FINISHED"`); got != 1 {
		t.Fatalf("RUN_FINISHED frames = %d, want 1 (synthetic only): %s", got, body)
	}
}
