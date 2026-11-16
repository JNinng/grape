package httpapi

// 主线过滤快照纯函数直测：run_id 归属（随回答落库在 A 行）、用户消息的
// track 归属（CustomEvent 先于所属运行的 RUN_STARTED）与兄弟分支排除；
// SSE 组装与端点行为由 internal/server 的守卫测试覆盖。

import (
	"testing"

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
