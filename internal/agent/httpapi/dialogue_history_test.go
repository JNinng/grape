package httpapi

// 主线过滤快照纯函数直测：run_id 归属（运行启动时锚定在 A 行）、续跑运
// 行归属（resumeRunIDsOf，按工具调用关联）与用户消息的 track 归属
// （CustomEvent 先于所属运行的 RUN_STARTED）、兄弟分支排除；在途运行检
// 测（activeRunOf，含陈旧界限）与跟流驱动（followLoop，重放段转发/终止
// 语义）同文件覆盖。SSE 组装与端点行为由 dialogue_history_active_test.go
// 的 handler 级测试覆盖。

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

// timedTrackPayloads 把事件序列编码为带显式时间戳的 track 载荷（生产写
// 入时间戳单调，陈旧界限测试以显式值驱动，相邻事件间隔 1 秒）。
func timedTrackPayloads(t *testing.T, base time.Time, events ...aguievents.Event) []session.TrackEvent {
	t.Helper()
	out := trackPayloads(t, events...)
	for i := range out {
		out[i].Timestamp = base.Add(time.Duration(i) * time.Second)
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
	ids := collectMainlineMessageIDs(events, map[string]bool{"run-1": true}, nil)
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
	ids := collectMainlineMessageIDs(events, map[string]bool{"run-main": true}, nil)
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
	if ids := collectMainlineMessageIDs(events, nil, nil); len(ids) != 0 {
		t.Fatalf("ids = %v, want empty", ids)
	}
}

// TestCollectMainlineMessageIDsExcludesFlushOnlyRunButKeepsItsUserMessage
// 验证跟流形态的在途排除边界：flushOnlyRuns 只在途运行 RUN_STARTED 处收
// 敛暂存的用户消息（这一轮的提问要进快照），运行自身的消息不计入——
// 全部消息由跟流重放段提供，计入快照会重叠。
func TestCollectMainlineMessageIDsExcludesFlushOnlyRunButKeepsItsUserMessage(t *testing.T) {
	events := trackPayloads(t,
		userMessageEvent("msg-live-user"),
		aguievents.NewRunStartedEvent("th", "run-live"),
		aguievents.NewTextMessageStartEvent("msg-live-answer"),
	)
	ids := collectMainlineMessageIDs(events, map[string]bool{"run-1": true}, map[string]bool{"run-live": true})
	if !ids["msg-live-user"] {
		t.Fatalf("inflight round user message missing in %v", ids)
	}
	if ids["msg-live-answer"] {
		t.Fatalf("inflight run own message leaked into %v", ids)
	}
}

// TestCollectMainlineMessageIDsKeepsUserMessageWithoutMainlineRuns 验证首
// 轮在途（尚无任何已收口主线运行）时用户消息仍进快照。
func TestCollectMainlineMessageIDsKeepsUserMessageWithoutMainlineRuns(t *testing.T) {
	events := trackPayloads(t,
		userMessageEvent("msg-live-user"),
		aguievents.NewRunStartedEvent("th", "run-live"),
	)
	ids := collectMainlineMessageIDs(events, nil, map[string]bool{"run-live": true})
	if !ids["msg-live-user"] {
		t.Fatalf("user message missing when no mainline runs in %v", ids)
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
	ids := collectMainlineMessageIDs(events, map[string]bool{"run-1": true}, nil)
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
	ids := collectMainlineMessageIDs(events, map[string]bool{"run-1": true}, nil)
	if ids["msg-sib-call"] || ids["msg-sib-result"] {
		t.Fatalf("sibling tool call message leaked into mainline: %v", ids)
	}
}

// resumedRunEvents 构造续跑归属判定的最小事件序列：被承接运行的段内发
// 出过 toolCallID 的工具调用（无终态模拟中断），续跑段按真实形态构造
// （RUN_STARTED → 工具结果 → 后续输出 → 终态）。
func resumedRunEvents(interruptedRunID, toolCallID, resumeRunID string, extra ...aguievents.Event) []aguievents.Event {
	events := []aguievents.Event{
		aguievents.NewRunStartedEvent("th", interruptedRunID),
		aguievents.NewToolCallStartEvent(toolCallID, "request_approval",
			aguievents.WithParentMessageID("m-"+interruptedRunID)),
		aguievents.NewRunStartedEvent("th", resumeRunID),
		aguievents.NewToolCallResultEvent("confirm-"+toolCallID, toolCallID, "approved"),
	}
	return append(events, extra...)
}

// TestResumeRunIDsOfAttributesResumeRunByToolCallAssociation 验证归属判据
// 本体：续跑运行的工具结果引用了主线成员发出的工具调用，即归属主线。
func TestResumeRunIDsOfAttributesResumeRunByToolCallAssociation(t *testing.T) {
	events := trackPayloads(t, resumedRunEvents("run-1", "call-1", "run-resume",
		aguievents.NewTextMessageStartEvent("m-resume", aguievents.WithRole("assistant")),
		aguievents.NewRunFinishedEvent("th", "run-resume"),
	)...)
	resumes := resumeRunIDsOf(events, map[string]bool{"run-1": true})
	if len(resumes) != 1 || !resumes["run-resume"] {
		t.Fatalf("resumes = %v, want only run-resume", resumes)
	}
}

// TestResumeRunIDsOfAttributesChainedResumeRuns 验证链式续跑：续跑承接的
// 运行先被归属，其后发出的工具调用即成为后继续跑的承接依据。
func TestResumeRunIDsOfAttributesChainedResumeRuns(t *testing.T) {
	events := trackPayloads(t,
		// R1：中断，工具调用 call-1 待确认。
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewToolCallStartEvent("call-1", "request_approval",
			aguievents.WithParentMessageID("m-1")),
		// R2：承接 R1，模型又发起 call-2 再次中断。
		aguievents.NewRunStartedEvent("th", "run-resume-1"),
		aguievents.NewToolCallResultEvent("confirm-1", "call-1", "approved"),
		aguievents.NewToolCallStartEvent("call-2", "request_approval",
			aguievents.WithParentMessageID("m-r1")),
		// R3：承接 R2 后收口。
		aguievents.NewRunStartedEvent("th", "run-resume-2"),
		aguievents.NewToolCallResultEvent("confirm-2", "call-2", "approved"),
		aguievents.NewRunFinishedEvent("th", "run-resume-2"),
	)
	resumes := resumeRunIDsOf(events, map[string]bool{"run-1": true})
	if len(resumes) != 2 || !resumes["run-resume-1"] || !resumes["run-resume-2"] {
		t.Fatalf("resumes = %v, want run-resume-1 and run-resume-2", resumes)
	}
}

// TestResumeRunIDsOfAttributesInterruptedRunWhenResumeIsAnchored 验证反向
// 归属：原始运行启动时锚定失败、A 行记的是续跑的 runId 时，被承接的原
// 始运行同样归属，中断前那段不至于从视图消失。
func TestResumeRunIDsOfAttributesInterruptedRunWhenResumeIsAnchored(t *testing.T) {
	events := trackPayloads(t, resumedRunEvents("run-1", "call-1", "run-resume",
		aguievents.NewTextMessageStartEvent("m-resume", aguievents.WithRole("assistant")),
		aguievents.NewRunFinishedEvent("th", "run-resume"),
	)...)
	resumes := resumeRunIDsOf(events, map[string]bool{"run-resume": true})
	if len(resumes) != 1 || !resumes["run-1"] {
		t.Fatalf("resumes = %v, want only run-1", resumes)
	}
}

// TestResumeRunIDsOfAttributesChainBackwards 验证反向归属可传递：只有链
// 尾的续跑在 A 行上，链上其余运行一并归属。
func TestResumeRunIDsOfAttributesChainBackwards(t *testing.T) {
	events := trackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewToolCallStartEvent("call-1", "request_approval",
			aguievents.WithParentMessageID("m-1")),
		aguievents.NewRunStartedEvent("th", "run-resume-1"),
		aguievents.NewToolCallResultEvent("confirm-1", "call-1", "approved"),
		aguievents.NewToolCallStartEvent("call-2", "request_approval",
			aguievents.WithParentMessageID("m-r1")),
		aguievents.NewRunStartedEvent("th", "run-resume-2"),
		aguievents.NewToolCallResultEvent("confirm-2", "call-2", "approved"),
		aguievents.NewRunFinishedEvent("th", "run-resume-2"),
	)
	resumes := resumeRunIDsOf(events, map[string]bool{"run-resume-2": true})
	if len(resumes) != 2 || !resumes["run-1"] || !resumes["run-resume-1"] {
		t.Fatalf("resumes = %v, want run-1 and run-resume-1", resumes)
	}
}

// TestResumeRunIDsOfKeepsNewRoundBetweenInterruptAndResume 验证中间插入的
// 新一轮不受影响：新一轮的工具结果只引用自身发出的调用（自引用不触发
// 归属），归属仍只落在承接 R1 的续跑上。
func TestResumeRunIDsOfKeepsNewRoundBetweenInterruptAndResume(t *testing.T) {
	events := trackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewToolCallStartEvent("call-1", "request_approval",
			aguievents.WithParentMessageID("m-1")),
		// 中断后用户先发起的新一轮：有用户消息、自己的运行与自引用的工
		// 具调用，已收口。
		userMessageEvent("msg-new-round"),
		aguievents.NewRunStartedEvent("th", "run-new-round"),
		aguievents.NewToolCallStartEvent("call-new", "echo",
			aguievents.WithParentMessageID("m-new")),
		aguievents.NewToolCallResultEvent("msg-new-result", "call-new", "ok"),
		aguievents.NewRunFinishedEvent("th", "run-new-round"),
		// 之后的续跑仍承接 R1。
		aguievents.NewRunStartedEvent("th", "run-resume"),
		aguievents.NewToolCallResultEvent("confirm-1", "call-1", "approved"),
		aguievents.NewRunFinishedEvent("th", "run-resume"),
	)
	resumes := resumeRunIDsOf(events, map[string]bool{"run-1": true, "run-new-round": true})
	if len(resumes) != 1 || !resumes["run-resume"] {
		t.Fatalf("resumes = %v, want only run-resume", resumes)
	}
}

// TestResumeRunIDsOfExcludesSiblingBranchResume 验证兄弟分支排除：被承接
// 的运行不在归属集（主线之外的中断运行）时，其续跑不归属。
func TestResumeRunIDsOfExcludesSiblingBranchResume(t *testing.T) {
	events := trackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewRunFinishedEvent("th", "run-1"),
		// 兄弟分支的中断运行与其续跑。
		aguievents.NewRunStartedEvent("th", "run-sibling"),
		aguievents.NewToolCallStartEvent("call-sib", "request_approval",
			aguievents.WithParentMessageID("m-sib")),
		aguievents.NewRunStartedEvent("th", "run-sibling-resume"),
		aguievents.NewToolCallResultEvent("confirm-sib", "call-sib", "approved"),
		aguievents.NewRunFinishedEvent("th", "run-sibling-resume"),
	)
	resumes := resumeRunIDsOf(events, map[string]bool{"run-1": true})
	if len(resumes) != 0 {
		t.Fatalf("resumes = %v, want empty", resumes)
	}
}

// TestResumeRunIDsOfExcludesAssistantInjectedRun 验证 assistant 注入运行
// 排除：无工具结果关联（外部注入消息只有文本）不归属。
func TestResumeRunIDsOfExcludesAssistantInjectedRun(t *testing.T) {
	events := trackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewToolCallStartEvent("call-1", "echo",
			aguievents.WithParentMessageID("m-1")),
		aguievents.NewToolCallResultEvent("msg-result", "call-1", "ok"),
		aguievents.NewRunFinishedEvent("th", "run-1"),
		aguievents.NewRunStartedEvent("th", "run-external"),
		aguievents.NewTextMessageStartEvent("m-external", aguievents.WithRole("assistant")),
		aguievents.NewRunFinishedEvent("th", "run-external"),
	)
	resumes := resumeRunIDsOf(events, map[string]bool{"run-1": true})
	if len(resumes) != 0 {
		t.Fatalf("resumes = %v, want empty", resumes)
	}
}

// TestResumeRunIDsOfIgnoresResultForUnknownToolCall 验证异常路径：工具结
// 果引用的调用 ID 不属于任何已归属运行（历史丢失等）时不归属。
func TestResumeRunIDsOfIgnoresResultForUnknownToolCall(t *testing.T) {
	events := trackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewRunFinishedEvent("th", "run-1"),
		aguievents.NewRunStartedEvent("th", "run-resume"),
		aguievents.NewToolCallResultEvent("confirm-ghost", "call-ghost", "approved"),
		aguievents.NewRunFinishedEvent("th", "run-resume"),
	)
	resumes := resumeRunIDsOf(events, map[string]bool{"run-1": true})
	if len(resumes) != 0 {
		t.Fatalf("resumes = %v, want empty", resumes)
	}
}

// TestResumeRunIDsOfEmptyWithoutMainlineRuns 验证空主线不判定（无承接对
// 象，续跑无从归属）。
func TestResumeRunIDsOfEmptyWithoutMainlineRuns(t *testing.T) {
	events := trackPayloads(t, resumedRunEvents("run-1", "call-1", "run-resume")...)
	if resumes := resumeRunIDsOf(events, nil); len(resumes) != 0 {
		t.Fatalf("resumes = %v, want empty", resumes)
	}
}

// TestCollectMainlineMessageIDsIncludesAttributedResumeMessages 验证归属
// 与收集的组合（一次性快照形态）：续跑已收口后，其消息 ID（工具结果消
// 息与文本消息）与承接轮一并进主线集合——这是续跑段输出不再从主线视图
// 消失的收集侧落点。
func TestCollectMainlineMessageIDsIncludesAttributedResumeMessages(t *testing.T) {
	events := trackPayloads(t,
		userMessageEvent("msg-user"),
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewTextMessageStartEvent("m-1", aguievents.WithRole("assistant")),
		aguievents.NewToolCallStartEvent("call-1", "request_approval",
			aguievents.WithParentMessageID("m-1")),
		aguievents.NewRunStartedEvent("th", "run-resume"),
		aguievents.NewToolCallResultEvent("confirm-1", "call-1", "approved"),
		aguievents.NewTextMessageStartEvent("m-resume", aguievents.WithRole("assistant")),
		aguievents.NewRunFinishedEvent("th", "run-resume"),
	)
	runIDs := map[string]bool{"run-1": true}
	for runID := range resumeRunIDsOf(events, runIDs) {
		runIDs[runID] = true
	}
	ids := collectMainlineMessageIDs(events, runIDs, nil)
	for _, want := range []string{"msg-user", "m-1", "confirm-1", "m-resume"} {
		if !ids[want] {
			t.Fatalf("message id %s missing in %v", want, ids)
		}
	}
}

// TestCollectMainlineMessageIDsExcludesAttributedResumeWhileFollowing 验证
// 归属与跟流形态的组合：在途的续跑运行虽已归属，仍按 flushOnlyRuns 排除
// 出快照（自身消息由整轮重放提供，计入快照会重叠），承接轮消息保留。
func TestCollectMainlineMessageIDsExcludesAttributedResumeWhileFollowing(t *testing.T) {
	events := trackPayloads(t,
		userMessageEvent("msg-user"),
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewTextMessageStartEvent("m-1", aguievents.WithRole("assistant")),
		aguievents.NewToolCallStartEvent("call-1", "request_approval",
			aguievents.WithParentMessageID("m-1")),
		aguievents.NewRunStartedEvent("th", "run-resume"),
		aguievents.NewToolCallResultEvent("confirm-1", "call-1", "approved"),
		aguievents.NewTextMessageStartEvent("m-resume", aguievents.WithRole("assistant")),
	)
	runIDs := map[string]bool{"run-1": true}
	for runID := range resumeRunIDsOf(events, runIDs) {
		runIDs[runID] = true
	}
	// 跟流形态：在途续跑先归属后剔除（handleHistory 的 delete 语义）。
	delete(runIDs, "run-resume")
	ids := collectMainlineMessageIDs(events, runIDs, map[string]bool{"run-resume": true})
	for _, want := range []string{"msg-user", "m-1"} {
		if !ids[want] {
			t.Fatalf("message id %s missing in %v", want, ids)
		}
	}
	if ids["confirm-1"] || ids["m-resume"] {
		t.Fatalf("inflight resume messages leaked into snapshot: %v", ids)
	}
}

// TestActiveRunOfDetectsFreshUnfinishedRun 验证在途检测的结构化结果：最
// 后一个 RUN_STARTED 之后无终态即在途，下标与时间戳取自其 RUN_STARTED。
func TestActiveRunOfDetectsFreshUnfinishedRun(t *testing.T) {
	now := time.Now()
	events := timedTrackPayloads(t, now.Add(-time.Minute),
		aguievents.NewRunStartedEvent("th", "run-old"),
		aguievents.NewRunFinishedEvent("th", "run-old"),
		aguievents.NewRunStartedEvent("th", "run-active"),
		aguievents.NewTextMessageStartEvent("msg-part", aguievents.WithRole("assistant")),
	)
	active, inflight := activeRunOf(events, now, 30*time.Minute)
	if !inflight {
		t.Fatal("fresh unfinished run not detected as active")
	}
	if active.runID != "run-active" {
		t.Fatalf("active runID = %q, want run-active", active.runID)
	}
	if active.index != 2 {
		t.Fatalf("active index = %d, want 2 (RUN_STARTED position)", active.index)
	}
	if want := now.Add(-time.Minute + 2*time.Second); !active.startedAt.Equal(want) {
		t.Fatalf("active startedAt = %v, want %v (RUN_STARTED track timestamp)", active.startedAt, want)
	}
}

// TestActiveRunOfEmptyAfterTerminal 验证终态已落即无在途。
func TestActiveRunOfEmptyAfterTerminal(t *testing.T) {
	now := time.Now()
	events := timedTrackPayloads(t, now.Add(-time.Minute),
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewRunFinishedEvent("th", "run-1"),
	)
	if _, inflight := activeRunOf(events, now, 30*time.Minute); inflight {
		t.Fatal("settled run detected as active")
	}
}

// TestActiveRunOfIgnoresStaleRunStartedWithoutTerminal 验证陈旧界限：
// RUN_STARTED 早于 now-ttl 仍无终态的视为崩溃遗留，不算在途——否则每
// 次打开会话都空转跟流到超时。
func TestActiveRunOfIgnoresStaleRunStartedWithoutTerminal(t *testing.T) {
	now := time.Now()
	ttl := 30 * time.Minute
	events := timedTrackPayloads(t, now.Add(-2*ttl),
		aguievents.NewRunStartedEvent("th", "run-crashed"),
		aguievents.NewTextMessageStartEvent("msg-part", aguievents.WithRole("assistant")),
	)
	if _, inflight := activeRunOf(events, now, ttl); inflight {
		t.Fatal("stale RUN_STARTED without terminal detected as active")
	}
}

// TestActiveRunOfKeepsRunStartedAtStaleBoundary 验证界限值语义：恰在
// now-ttl 上的 RUN_STARTED 仍在途（陈旧判定为严格早于界限）。
func TestActiveRunOfKeepsRunStartedAtStaleBoundary(t *testing.T) {
	now := time.Now()
	ttl := 30 * time.Minute
	events := timedTrackPayloads(t, now.Add(-ttl),
		aguievents.NewRunStartedEvent("th", "run-edge"),
	)
	if _, inflight := activeRunOf(events, now, ttl); !inflight {
		t.Fatal("RUN_STARTED exactly at stale boundary treated as stale")
	}
}

// followFetch 把事件分组按调用次序返回（模拟增量拉取：首轮为快照读取
// （含在途重放段），后续轮次事件追加；分组耗尽后恒返回最后一组）。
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
		aguievents.NewRunStartedEvent("th", "run-0"),
		aguievents.NewRunFinishedEvent("th", "run-0"),
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewTextMessageStartEvent("msg-part", aguievents.WithRole("assistant")),
	)
	increment := trackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-0"),
		aguievents.NewRunFinishedEvent("th", "run-0"),
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewTextMessageStartEvent("msg-part", aguievents.WithRole("assistant")),
		aguievents.NewTextMessageContentEvent("msg-part", "增量"),
		aguievents.NewTextMessageEndEvent("msg-part"),
		aguievents.NewRunFinishedEvent("th", "run-1"),
	)
	fetch := &followFetch{calls: [][]session.TrackEvent{baseline, increment}}
	rec := httptest.NewRecorder()
	start := time.Now()
	// baseline 是在途运行 RUN_STARTED 的下标：之前的快照段不重发，之后
	// 整轮重放。
	followLoop(context.Background(), rec, rec, fetch.next, "run-1", 2, 30*time.Second)
	if elapsed := time.Since(start); elapsed < followPollInterval {
		t.Fatalf("follow returned in %v, want at least one poll interval", elapsed)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"增量"`) || !strings.Contains(body, `"RUN_FINISHED"`) {
		t.Fatalf("follow body missing forwarded events:\n%s", body)
	}
	// 快照段（已收口轮次）不重发。
	if strings.Contains(body, "run-0") {
		t.Fatalf("settled segment replayed in follow:\n%s", body)
	}
	// 重放段与增量各自恰好一次。
	if got := strings.Count(body, "TEXT_MESSAGE_START"); got != 1 {
		t.Fatalf("TEXT_MESSAGE_START frames = %d, want 1:\n%s", got, body)
	}
	if got := strings.Count(body, `"增量"`); got != 1 {
		t.Fatalf("increment occurrences = %d, want 1:\n%s", got, body)
	}
}

// TestFollowLoopForwardsFollowedRunStarted 验证同 runId 的 RUN_STARTED 属
// 重放段（快照已排除在途运行自身事件），转发而非静默跳过。
func TestFollowLoopForwardsFollowedRunStarted(t *testing.T) {
	baseline := trackPayloads(t, aguievents.NewRunStartedEvent("th", "run-1"))
	terminal := trackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewRunFinishedEvent("th", "run-1"),
	)
	fetch := &followFetch{calls: [][]session.TrackEvent{baseline, terminal}}
	rec := httptest.NewRecorder()
	followLoop(context.Background(), rec, rec, fetch.next, "run-1", 0, 30*time.Second)
	body := rec.Body.String()
	if got := strings.Count(body, `"type":"RUN_STARTED"`); got != 1 {
		t.Fatalf("RUN_STARTED frames = %d, want 1 (replayed):\n%s", got, body)
	}
	if !strings.Contains(body, `"runId":"run-1"`) {
		t.Fatalf("followed RUN_STARTED not forwarded:\n%s", body)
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
	followLoop(context.Background(), rec, rec, fetch.next, "run-1", 0, 30*time.Second)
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
	followLoop(context.Background(), rec, rec, fetch.next, "run-1", 0, 1500*time.Millisecond)
	if time.Since(start) < 1200*time.Millisecond {
		t.Fatal("follow exited before deadline")
	}
	if !strings.Contains(rec.Body.String(), ": ping") {
		t.Fatalf("heartbeat comments missing:\n%s", rec.Body.String())
	}
}

func TestFollowLoopContinuesAfterFetchError(t *testing.T) {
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
	followLoop(context.Background(), rec, rec, fetch, "run-1", 0, 30*time.Second)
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
		followLoop(ctx, rec, rec, fetch.next, "run-1", 0, 30*time.Second)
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
