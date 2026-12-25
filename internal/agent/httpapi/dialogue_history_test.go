package httpapi

// 主线过滤快照纯函数直测：run_id 归属（运行启动时锚定在 A 行）、用户消
// 息的 track 归属（CustomEvent 先于所属运行的 RUN_STARTED）与兄弟分支
// 排除；在途运行检测与跟流驱动（followLoop）的转发/终止语义同文件覆盖。
// SSE 组装与端点行为由 internal/server 的守卫测试覆盖。

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"grape/internal/biz"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// trackPayloads 把事件序列编码为 track 载荷（框架 track 事件即事件 JSON）。
func trackPayloads(t *testing.T, events ...aguievents.Event) []session.TrackEvent {
	t.Helper()
	out := make([]session.TrackEvent, 0, len(events))
	for _, evt := range events {
		payload, err := evt.ToJSON()
		if err != nil {
			t.Fatalf("encode track event: %v", err)
		}
		out = append(out, session.TrackEvent{Payload: payload})
	}
	return out
}

// userMessageEvent 构造框架入站用户消息的 track 形态（CustomEvent 载荷
// 即消息本体）。
func userMessageEvent(id string) aguievents.Event {
	return aguievents.NewCustomEvent("trpc-agent-go.user_message", aguievents.WithValue(struct {
		ID string `json:"id"`
	}{ID: id}))
}

// dialogueHistoryTree 是单轮主线 + 一条兄弟分支的树：run_id 都在 A 行。
func dialogueHistoryTree() *biz.DialogueTree {
	return &biz.DialogueTree{
		ThreadID: "th",
		Nodes: []*biz.DialogueNode{
			{NodeID: "q1", Kind: biz.DialogueNodeKindQuestion},
			{NodeID: "a1", ParentID: "q1", Kind: biz.DialogueNodeKindAnswer, RunID: "run-1"},
			{NodeID: "a1x", ParentID: "q1", Kind: biz.DialogueNodeKindAnswer, RunID: "run-sibling"},
		},
		Mainline: []string{"q1", "a1"},
	}
}

func TestMainlineRunIDsOfCollectsAnswerRunIDsOnMainline(t *testing.T) {
	runs := mainlineRunIDsOf(dialogueHistoryTree())
	if len(runs) != 1 || !runs["run-1"] {
		t.Fatalf("mainline runs = %v, want only run-1", runs)
	}
}

func TestMainlineRunIDsOfSkipsUnansweredRounds(t *testing.T) {
	tree := dialogueHistoryTree()
	tree.Nodes = append(tree.Nodes, &biz.DialogueNode{NodeID: "a2", ParentID: "a1", Kind: biz.DialogueNodeKindAnswer})
	tree.Mainline = append(tree.Mainline, "a2")
	runs := mainlineRunIDsOf(tree)
	if len(runs) != 1 || !runs["run-1"] {
		t.Fatalf("mainline runs = %v, want only run-1", runs)
	}
}

func TestCollectMainlineMessageIDsAttributesUserMessageBeforeRunStart(t *testing.T) {
	events := trackPayloads(t,
		userMessageEvent("msg-user"),
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewTextMessageStartEvent("msg-assistant"),
		aguievents.NewToolCallResultEvent("msg-tool", "call-1", "ok"),
		aguievents.NewRunFinishedEvent("th", "run-1"),
	)
	ids := collectMainlineMessageIDs(events, map[string]bool{"run-1": true})
	for _, want := range []string{"msg-user", "msg-assistant", "msg-tool"} {
		if !ids[want] {
			t.Fatalf("message id %s missing in %v", want, ids)
		}
	}
}

func TestCollectMainlineMessageIDsExcludesSiblingBranch(t *testing.T) {
	events := trackPayloads(t,
		userMessageEvent("msg-sibling"),
		aguievents.NewRunStartedEvent("th", "run-sibling"),
		aguievents.NewTextMessageStartEvent("msg-sibling-answer"),
		aguievents.NewRunFinishedEvent("th", "run-sibling"),
		userMessageEvent("msg-main"),
		aguievents.NewRunStartedEvent("th", "run-main"),
		aguievents.NewTextMessageStartEvent("msg-main-answer"),
		aguievents.NewRunFinishedEvent("th", "run-main"),
	)
	ids := collectMainlineMessageIDs(events, map[string]bool{"run-main": true})
	if !ids["msg-main"] || !ids["msg-main-answer"] {
		t.Fatalf("mainline ids missing in %v", ids)
	}
	if ids["msg-sibling"] || ids["msg-sibling-answer"] {
		t.Fatalf("sibling ids leaked into %v", ids)
	}
}

func TestCollectMainlineMessageIDsEmptyWithoutMainlineRuns(t *testing.T) {
	events := trackPayloads(t,
		userMessageEvent("msg-user"),
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewTextMessageStartEvent("msg-assistant"),
		aguievents.NewRunFinishedEvent("th", "run-1"),
	)
	if ids := collectMainlineMessageIDs(events, nil); len(ids) != 0 {
		t.Fatalf("ids = %v, want empty", ids)
	}
}

// TestCollectMainlineMessageIDsCollectsToolCallParentMessage 验证纯工具调用
// 轮的主线归属：TOOL_CALL_START 的 parentMessageId 必须计入，否则快照只剩
// 工具结果消息、前端把它折叠成名称未知的孤儿工具项。
func TestCollectMainlineMessageIDsCollectsToolCallParentMessage(t *testing.T) {
	events := trackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewToolCallStartEvent("call-1", "call_tool",
			aguievents.WithParentMessageID("msg-tool-call")),
		aguievents.NewToolCallArgsEvent("call-1", `{}`),
		aguievents.NewToolCallEndEvent("call-1"),
		aguievents.NewToolCallResultEvent("msg-tool-result", "call-1", "ok"),
		aguievents.NewRunFinishedEvent("th", "run-1"),
	)
	ids := collectMainlineMessageIDs(events, map[string]bool{"run-1": true})
	for _, want := range []string{"msg-tool-call", "msg-tool-result"} {
		if !ids[want] {
			t.Fatalf("message id %s missing in %v", want, ids)
		}
	}
}

// TestCollectMainlineMessageIDsSkipsSiblingToolCallParentMessage 验证兄弟
// 分支的工具调用所属助手消息不进主线快照。
func TestCollectMainlineMessageIDsSkipsSiblingToolCallParentMessage(t *testing.T) {
	events := trackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-sibling"),
		aguievents.NewToolCallStartEvent("call-sib", "echo",
			aguievents.WithParentMessageID("msg-sib-call")),
		aguievents.NewToolCallResultEvent("msg-sib-result", "call-sib", "ok"),
		aguievents.NewRunFinishedEvent("th", "run-sibling"),
	)
	ids := collectMainlineMessageIDs(events, map[string]bool{"run-1": true})
	if ids["msg-sib-call"] || ids["msg-sib-result"] {
		t.Fatalf("sibling tool call message leaked into mainline: %v", ids)
	}
}

// TestActiveRunIDOfDetectsUnfinishedLastRun 验证在途运行检测：最后一个
// RUN_STARTED 之后无终态即在途；终态已落即无在途。
func TestActiveRunIDOfDetectsUnfinishedLastRun(t *testing.T) {
	inflight := trackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-old"),
		aguievents.NewRunFinishedEvent("th", "run-old"),
		aguievents.NewRunStartedEvent("th", "run-active"),
		aguievents.NewTextMessageStartEvent("msg-part"),
	)
	if got := activeRunIDOf(inflight); got != "run-active" {
		t.Fatalf("active = %q, want run-active", got)
	}
	settled := trackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewRunFinishedEvent("th", "run-1"),
	)
	if got := activeRunIDOf(settled); got != "" {
		t.Fatalf("active = %q, want empty on settled run", got)
	}
}

// followFetch 把事件分组按调用次序返回（模拟增量拉取：首轮与快照基线
// 一致，后续轮次事件追加；分组耗尽后恒返回最后一组）。
type followFetch struct {
	calls [][]session.TrackEvent
	index int
}

func (f *followFetch) next() ([]session.TrackEvent, error) {
	group := f.calls[f.index]
	if f.index < len(f.calls)-1 {
		f.index++
	}
	return group, nil
}

func TestFollowLoopForwardsEventsUntilTerminal(t *testing.T) {
	// 框架产出的 TEXT_MESSAGE_START 恒带 role（缺 role 的载荷过不了
	// EventFromJSON 校验），测试事件按真实形态构造。
	baseline := trackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewTextMessageStartEvent("msg-part", aguievents.WithRole("assistant")),
	)
	increment := trackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewTextMessageStartEvent("msg-part", aguievents.WithRole("assistant")),
		aguievents.NewTextMessageContentEvent("msg-part", "增量"),
		aguievents.NewTextMessageEndEvent("msg-part"),
		aguievents.NewRunFinishedEvent("th", "run-1"),
	)
	fetch := &followFetch{calls: [][]session.TrackEvent{baseline, increment}}
	rec := httptest.NewRecorder()
	flusher := rec
	start := time.Now()
	followLoop(context.Background(), rec, flusher, fetch.next, "run-1", len(baseline), 30*time.Second)
	if elapsed := time.Since(start); elapsed < followPollInterval {
		t.Fatalf("follow returned in %v, want at least one poll interval", elapsed)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"增量"`) || !strings.Contains(body, `"RUN_FINISHED"`) {
		t.Fatalf("follow body missing forwarded events:\n%s", body)
	}
	// 基线段（RUN_STARTED 与 TEXT_MESSAGE_START）不重发：快照已覆盖。
	if strings.Contains(body, "TEXT_MESSAGE_START") {
		t.Fatalf("baseline event replayed in follow:\n%s", body)
	}
}

func TestFollowLoopStopsOnForeignRunStart(t *testing.T) {
	baseline := trackPayloads(t, aguievents.NewRunStartedEvent("th", "run-1"))
	foreign := trackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewRunStartedEvent("th", "run-other"),
	)
	fetch := &followFetch{calls: [][]session.TrackEvent{baseline, foreign}}
	rec := httptest.NewRecorder()
	followLoop(context.Background(), rec, rec, fetch.next, "run-1", len(baseline), 30*time.Second)
	if strings.Contains(rec.Body.String(), "run-other") {
		t.Fatalf("foreign run event forwarded:\n%s", rec.Body.String())
	}
}

func TestFollowLoopRespectsDeadlineWithoutTerminal(t *testing.T) {
	baseline := trackPayloads(t, aguievents.NewRunStartedEvent("th", "run-1"))
	fetch := &followFetch{calls: [][]session.TrackEvent{baseline}}
	rec := httptest.NewRecorder()
	start := time.Now()
	// 无终态且事件不再增长：跟流到 ttl 到期退出（短 ttl 驱动，验证到期
	// 收束而不挂死）。
	followLoop(context.Background(), rec, rec, fetch.next, "run-1", len(baseline), 1500*time.Millisecond)
	if time.Since(start) < 1200*time.Millisecond {
		t.Fatal("follow exited before deadline")
	}
	if !strings.Contains(rec.Body.String(), ": ping") {
		t.Fatalf("heartbeat comments missing:\n%s", rec.Body.String())
	}
}

func TestFollowLoopContinuesAfterFetchError(t *testing.T) {
	baseline := trackPayloads(t, aguievents.NewRunStartedEvent("th", "run-1"))
	calls := 0
	terminal := trackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewRunFinishedEvent("th", "run-1"),
	)
	fetch := func() ([]session.TrackEvent, error) {
		calls++
		if calls == 1 {
			return nil, context.DeadlineExceeded
		}
		return terminal, nil
	}
	rec := httptest.NewRecorder()
	followLoop(context.Background(), rec, rec, fetch, "run-1", len(baseline), 30*time.Second)
	if !strings.Contains(rec.Body.String(), `"RUN_FINISHED"`) {
		t.Fatalf("terminal not forwarded after transient fetch error:\n%s", rec.Body.String())
	}
}

// TestFollowLoopStopsOnCanceledContext 验证客户端断开（ctx 取消）即退出。
func TestFollowLoopStopsOnCanceledContext(t *testing.T) {
	baseline := trackPayloads(t, aguievents.NewRunStartedEvent("th", "run-1"))
	fetch := &followFetch{calls: [][]session.TrackEvent{baseline}}
	ctx, cancel := context.WithCancel(context.Background())
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		followLoop(ctx, rec, rec, fetch.next, "run-1", len(baseline), 30*time.Second)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("follow did not exit on canceled context")
	}
}
