package agent

// 恢复续跑（ack 恢复路径，无 forwardedProps、以 tool/user 结尾）的归属
// 推导直测：resolver 按工具调用归属注入被承接轮次的父链 key（三种主线
// 形态 + 推导不出回落），锚定按归属落到被承接轮次的提问（含幂等冲突与
// 回落防护）。live（forwardedProps）与存量会话行为不变的对照同文件覆盖。

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"grape/internal/biz"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	aguitypes "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	framework "trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// fakeTrackReader 是 trackEventReader 的替身：返回预置事件或错误，并记
// 录读取时会话键（断言按正确的会话作用域读取）。
type fakeTrackReader struct {
	events []session.TrackEvent
	err    error
	keys   []session.Key
}

func (r *fakeTrackReader) GetTrackEvents(_ context.Context, key session.Key, _ session.Track, _ ...session.Option) (*session.TrackEvents, error) {
	r.keys = append(r.keys, key)
	if r.err != nil {
		return nil, r.err
	}
	return &session.TrackEvents{Events: r.events}, nil
}

// resumeTrackPayloads 把事件序列编码为 track 载荷（框架 track 事件即事
// 件 JSON）。
func resumeTrackPayloads(t *testing.T, events ...aguievents.Event) []session.TrackEvent {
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

// resumeInput 构造恢复续跑的输入形态：无 forwardedProps、以 tool 消息结
// 尾（ToolCallID 即被中断运行的待确认调用）。
func resumeInput(threadID, runID, toolCallID string) *adapter.RunAgentInput {
	return &adapter.RunAgentInput{
		ThreadID: threadID,
		RunID:    runID,
		Messages: []aguitypes.Message{{Role: aguitypes.RoleTool, ToolCallID: toolCallID}},
	}
}

// captureLogger 输出到内存缓冲：回落路径的 Warn 日志是可观察行为，用例
// 显式断言。
func captureLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, nil)), &buf
}

// assertFallbackWarn 断言一次回落 Warn 落日志。
func assertFallbackWarn(t *testing.T, buf *bytes.Buffer) {
	t.Helper()
	if !strings.Contains(buf.String(), "level=WARN") || !strings.Contains(buf.String(), "falling back to mainline leaf") {
		t.Fatalf("fallback warn missing in log: %q", buf.String())
	}
}

// passthroughBase 记录调用次数的基础解析器替身（不追加任何选项）。
func passthroughBase(calls *int) func(context.Context, *adapter.RunAgentInput) ([]framework.RunOption, error) {
	return func(context.Context, *adapter.RunAgentInput) ([]framework.RunOption, error) {
		*calls++
		return nil, nil
	}
}

// appliedFilterKey 应用全部运行选项并取注入的 filter key。
func appliedFilterKey(t *testing.T, opts []framework.RunOption) string {
	t.Helper()
	ro := &framework.RunOptions{}
	for _, opt := range opts {
		opt(ro)
	}
	return ro.EventFilterKey
}

// qn/an 构造树节点（Selected 显式声明，主线由 selected 决定）。
func qn(nodeID, parentID string, order int32, selected bool) *biz.DialogueNode {
	return &biz.DialogueNode{ThreadID: "th", NodeID: nodeID, ParentID: parentID,
		Kind: biz.DialogueNodeKindQuestion, SiblingOrder: order, Selected: selected}
}

func an(nodeID, parentID, runID string) *biz.DialogueNode {
	return &biz.DialogueNode{ThreadID: "th", NodeID: nodeID, ParentID: parentID,
		Kind: biz.DialogueNodeKindAnswer, RunID: runID}
}

// interruptedTrack 是被中断运行 R1 的 track 末段：RUN_STARTED 后发出
// call-1 即中断（无终态）。
func interruptedTrack(t *testing.T) []session.TrackEvent {
	return resumeTrackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewToolCallStartEvent("call-1", "update_my_nickname"),
	)
}

// resumeRepoOffMainline 是「被中断轮已切出主线」的树：主线在 a1 的分叉
// 组改选 n2x，被承接轮次（n2，原运行 run-1）留在主线之外。
func resumeRepoOffMainline() []*biz.DialogueNode {
	return []*biz.DialogueNode{
		qn("n1", "", 1, true),
		an("a1", "n1", "run-0"),
		qn("n2", "a1", 1, false),
		an("a2", "n2", "run-1"),
		qn("n2x", "a1", 2, true),
	}
}

// resumeRepoMainlineExtended 是「中断后主线延长」的树：新一轮 q3 挂在
// a2 之后成为主线叶，被承接轮次仍在主线上（非叶）。
func resumeRepoMainlineExtended() []*biz.DialogueNode {
	return []*biz.DialogueNode{
		qn("n1", "", 1, true),
		an("a1", "n1", "run-0"),
		qn("n2", "a1", 1, true),
		an("a2", "n2", "run-1"),
		qn("q3", "a2", 1, true),
	}
}

// resumeRepoMainlineIntact 是「主线未动」的树：被承接轮次就是主线叶。
func resumeRepoMainlineIntact() []*biz.DialogueNode {
	return []*biz.DialogueNode{
		qn("n1", "", 1, true),
		an("a1", "n1", "run-0"),
		qn("n2", "a1", 1, true),
		an("a2", "n2", "run-1"),
	}
}

func TestDialogueRunOptionResolver_resume_injects_source_round_key_off_mainline(t *testing.T) {
	// 被中断轮已切出主线：续跑注入的是该轮原始运行的 key（其父链），而
	// 非当前主线叶的兄弟 key。
	repo := newAnchorFakeRepo(resumeRepoOffMainline()...)
	reader := &fakeTrackReader{events: interruptedTrack(t)}
	uc := biz.NewDialogueUsecase(repo)
	calls := 0
	resolver := dialogueRunOptionResolver(uc, reader, "grape-agent", anchorLogger(), passthroughBase(&calls))
	opts, err := resolver(anchorIdentityCtx(context.Background()), resumeInput("th", "run-2", "call-1"))
	if err != nil {
		t.Fatalf("resolver: %v", err)
	}
	if calls != 1 {
		t.Fatalf("base calls = %d, want 1", calls)
	}
	if key := appliedFilterKey(t, opts); key != "grape-agent/n1/a1/n2" {
		t.Fatalf("key = %s, want grape-agent/n1/a1/n2 (source round's parent chain)", key)
	}
	// track 按本次会话与 app 作用域读取。
	if len(reader.keys) != 1 || reader.keys[0].SessionID != "th" || reader.keys[0].AppName != "grape-agent" {
		t.Fatalf("track keys = %v, want one read of th/grape-agent", reader.keys)
	}
}

func TestDialogueRunOptionResolver_resume_injects_source_round_key_after_mainline_extended(t *testing.T) {
	// 中断后主线延长（新一轮是其后代）：仍注入被承接轮次的 key。
	repo := newAnchorFakeRepo(resumeRepoMainlineExtended()...)
	reader := &fakeTrackReader{events: interruptedTrack(t)}
	uc := biz.NewDialogueUsecase(repo)
	calls := 0
	resolver := dialogueRunOptionResolver(uc, reader, "grape-agent", anchorLogger(), passthroughBase(&calls))
	opts, err := resolver(anchorIdentityCtx(context.Background()), resumeInput("th", "run-2", "call-1"))
	if err != nil {
		t.Fatalf("resolver: %v", err)
	}
	if key := appliedFilterKey(t, opts); key != "grape-agent/n1/a1/n2" {
		t.Fatalf("key = %s, want grape-agent/n1/a1/n2", key)
	}
}

func TestDialogueRunOptionResolver_resume_mainline_intact_matches_mainline_leaf(t *testing.T) {
	// 主线未动：归属推导与主线叶推导同 key，行为不变。
	repo := newAnchorFakeRepo(resumeRepoMainlineIntact()...)
	reader := &fakeTrackReader{events: interruptedTrack(t)}
	uc := biz.NewDialogueUsecase(repo)
	calls := 0
	resolver := dialogueRunOptionResolver(uc, reader, "grape-agent", anchorLogger(), passthroughBase(&calls))
	opts, err := resolver(anchorIdentityCtx(context.Background()), resumeInput("th", "run-2", "call-1"))
	if err != nil {
		t.Fatalf("resolver: %v", err)
	}
	if key := appliedFilterKey(t, opts); key != "grape-agent/n1/a1/n2" {
		t.Fatalf("key = %s, want grape-agent/n1/a1/n2", key)
	}
}

func TestDialogueRunOptionResolver_resume_falls_back_to_mainline_leaf_when_derivation_fails(t *testing.T) {
	// 推导不出的各类原因（无 track 能力、读取失败、调用不在 track、被承
	// 接运行没有 A 行）：回落主线叶推导并记 Warn。
	source := func(t *testing.T, reader trackEventReader) (*bytes.Buffer, []framework.RunOption, error) {
		t.Helper()
		repo := newAnchorFakeRepo(resumeRepoMainlineIntact()...)
		uc := biz.NewDialogueUsecase(repo)
		logger, buf := captureLogger()
		calls := 0
		resolver := dialogueRunOptionResolver(uc, reader, "grape-agent", logger, passthroughBase(&calls))
		opts, err := resolver(anchorIdentityCtx(context.Background()), resumeInput("th", "run-2", "call-1"))
		return buf, opts, err
	}
	unknownCallTrack := resumeTrackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-1"),
		aguievents.NewToolCallStartEvent("other-call", "echo"),
	)
	ghostRunTrack := resumeTrackPayloads(t,
		aguievents.NewRunStartedEvent("th", "run-ghost"),
		aguievents.NewToolCallStartEvent("call-1", "update_my_nickname"),
	)
	cases := []struct {
		name   string
		reader trackEventReader
	}{
		{"no track capability", nil},
		{"track read fails", &fakeTrackReader{err: session.ErrTrackEventsNotFound}},
		{"tool call not in track", &fakeTrackReader{events: unknownCallTrack}},
		{"source run has no answer row", &fakeTrackReader{events: ghostRunTrack}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf, opts, err := source(t, tc.reader)
			if err != nil {
				t.Fatalf("resolver: %v", err)
			}
			// 回落 = 主线叶（主线未动树上即被承接轮次自身）的 key。
			if key := appliedFilterKey(t, opts); key != "grape-agent/n1/a1/n2" {
				t.Fatalf("key = %s, want grape-agent/n1/a1/n2 via mainline leaf fallback", key)
			}
			assertFallbackWarn(t, buf)
		})
	}
}

func TestDialogueRunOptionResolver_forwarded_props_and_legacy_unchanged(t *testing.T) {
	repo := newAnchorFakeRepo(resumeRepoMainlineIntact()...)
	reader := &fakeTrackReader{}
	uc := biz.NewDialogueUsecase(repo)
	logger, buf := captureLogger()
	calls := 0
	resolver := dialogueRunOptionResolver(uc, reader, "grape-agent", logger, passthroughBase(&calls))
	ctx := anchorIdentityCtx(context.Background())
	// live 路径：forwardedProps 指向主线上的提问，按 ResolveFilterKey 注
	// 入；普通运行不读 track。
	live := &adapter.RunAgentInput{
		ThreadID: "th",
		RunID:    "run-live",
		Messages: []aguitypes.Message{{Role: aguitypes.RoleUser}},
		ForwardedProps: map[string]any{
			"dialogue": map[string]any{"nodeId": "n2"},
		},
	}
	opts, err := resolver(ctx, live)
	if err != nil {
		t.Fatalf("live resolver: %v", err)
	}
	if key := appliedFilterKey(t, opts); key != "grape-agent/n1/a1/n2" {
		t.Fatalf("live key = %s, want grape-agent/n1/a1/n2", key)
	}
	if len(reader.keys) != 0 {
		t.Fatalf("live run read track %v times, want none", reader.keys)
	}
	// 存量无树会话：不注入任何 key，保持框架默认行为。
	legacy := &adapter.RunAgentInput{
		ThreadID: "legacy",
		RunID:    "run-legacy",
		Messages: []aguitypes.Message{{Role: aguitypes.RoleUser}},
	}
	if opts, err = resolver(ctx, legacy); err != nil {
		t.Fatalf("legacy resolver: %v", err)
	}
	if key := appliedFilterKey(t, opts); key != "" {
		t.Fatalf("legacy key = %s, want none", key)
	}
	// assistant 结尾的外部注入运行：主线叶推导、无恢复回落 Warn。
	injected := &adapter.RunAgentInput{
		ThreadID: "th",
		RunID:    "run-injected",
		Messages: []aguitypes.Message{{Role: aguitypes.RoleAssistant}},
	}
	if opts, err = resolver(ctx, injected); err != nil {
		t.Fatalf("injected resolver: %v", err)
	}
	if key := appliedFilterKey(t, opts); key != "grape-agent/n1/a1/n2" {
		t.Fatalf("injected key = %s, want grape-agent/n1/a1/n2", key)
	}
	if len(reader.keys) != 0 {
		t.Fatalf("injected run read track %v times, want none", reader.keys)
	}
	if strings.Contains(buf.String(), "falling back") {
		t.Fatalf("unexpected fallback warn for live/legacy/injected: %q", buf.String())
	}
}

func TestDialogueRunOptionResolver_resume_rejects_when_fallback_fails_on_tree(t *testing.T) {
	// 树化会话上回落推导也失败（A 行父节点悬空、树无根）：拒绝运行
	// （fail-closed），绝不回落空 key 或默认 key。
	repo := newAnchorFakeRepo(an("a2", "ghost", "run-1"))
	reader := &fakeTrackReader{events: interruptedTrack(t)}
	uc := biz.NewDialogueUsecase(repo)
	calls := 0
	resolver := dialogueRunOptionResolver(uc, reader, "grape-agent", anchorLogger(), passthroughBase(&calls))
	_, err := resolver(anchorIdentityCtx(context.Background()), resumeInput("th", "run-2", "call-1"))
	if err == nil {
		t.Fatal("derivation failure on tree session: want error, got none")
	}
	if calls != 0 {
		t.Fatalf("base calls = %d, want 0 (run rejected)", calls)
	}
}

func TestAnchorDialogueAnswer_resume_anchors_source_question_off_mainline(t *testing.T) {
	// 被中断轮已切出主线：续跑锚定尝试落到该轮的提问 n2，而不是当前主
	// 线叶 n2x。归属成功的锚定必然撞该轮已有 A 行（QuestionByRunID 正是
	// 经 A 行找到提问的），落库按幂等吞掉，以尝试目标为观察点。
	repo := newAnchorFakeRepo(resumeRepoOffMainline()...)
	reader := &fakeTrackReader{events: interruptedTrack(t)}
	uc := biz.NewDialogueUsecase(repo)
	anchor := anchorDialogueAnswer(uc, reader, "grape-agent", anchorLogger())
	anchor(anchorIdentityCtx(context.Background()), resumeInput("th", "run-2", "call-1"))
	waitAnchorAttempt(t, repo, "n2")
	waitAnchor(t, repo, false)
}

func TestAnchorDialogueAnswer_resume_anchor_after_mainline_extended(t *testing.T) {
	// 中断后主线延长：锚定尝试仍落到被承接轮次的提问 n2（主线叶是 q3，
	// 旧行为会把续跑 runId 错写在 q3 的 A 行上）；该轮已有 a2 行，落库
	// 按幂等吞掉。
	repo := newAnchorFakeRepo(resumeRepoMainlineExtended()...)
	reader := &fakeTrackReader{events: interruptedTrack(t)}
	uc := biz.NewDialogueUsecase(repo)
	anchor := anchorDialogueAnswer(uc, reader, "grape-agent", anchorLogger())
	anchor(anchorIdentityCtx(context.Background()), resumeInput("th", "run-2", "call-1"))
	waitAnchorAttempt(t, repo, "n2")
	waitAnchor(t, repo, false)
}

func TestAnchorDialogueAnswer_fallback_with_unanswered_leaf_question_never_anchors(t *testing.T) {
	// 回落防护（有 track 能力但推导不出）：主线叶是从未运行的提问时不锚
	// 定，续跑的 runId 不得写在它的 A 行上。
	repo := newAnchorFakeRepo(resumeRepoMainlineExtended()...) // 主线叶 q3 未运行
	reader := &fakeTrackReader{}                               // 空事件：call-1 不在 track
	uc := biz.NewDialogueUsecase(repo)
	logger, buf := captureLogger()
	anchor := anchorDialogueAnswer(uc, reader, "grape-agent", logger)
	anchor(anchorIdentityCtx(context.Background()), resumeInput("th", "run-2", "call-1"))
	waitAnchor(t, repo, false)
	assertFallbackWarn(t, buf)
}

// wakeInput 构造 taskrun 唤醒运行的输入形态：RunID 以 taskresult- 开头、
// 无 forwardedProps、以 user 消息结尾（回送器注入形态，见 taskrun.go）。
func wakeInput(threadID, runID string) *adapter.RunAgentInput {
	return &adapter.RunAgentInput{
		ThreadID: threadID,
		RunID:    runID,
		Messages: []aguitypes.Message{{
			Role:    aguitypes.RoleUser,
			Name:    messageNameTaskRun,
			Content: "[taskrun] Background task finished.",
		}},
	}
}

func TestDialogueRunOptionResolver_wake_input_goes_straight_to_mainline_leaf(t *testing.T) {
	// 唤醒运行直接走主线叶推导：不读 track（不触发归属推导）、不记回落
	// Warn，注入的 key 与主线叶推导一致（行为与降噪前等价）。
	repo := newAnchorFakeRepo(resumeRepoMainlineIntact()...)
	reader := &fakeTrackReader{}
	uc := biz.NewDialogueUsecase(repo)
	logger, buf := captureLogger()
	calls := 0
	resolver := dialogueRunOptionResolver(uc, reader, "grape-agent", logger, passthroughBase(&calls))
	opts, err := resolver(anchorIdentityCtx(context.Background()), wakeInput("th", taskRunWakeRunIDPrefix+"abc"))
	if err != nil {
		t.Fatalf("resolver: %v", err)
	}
	if calls != 1 {
		t.Fatalf("base calls = %d, want 1", calls)
	}
	if key := appliedFilterKey(t, opts); key != "grape-agent/n1/a1/n2" {
		t.Fatalf("key = %s, want grape-agent/n1/a1/n2 via mainline leaf", key)
	}
	if len(reader.keys) != 0 {
		t.Fatalf("track reads = %d, want 0 (resume derivation must be skipped)", len(reader.keys))
	}
	if strings.Contains(buf.String(), "WARN") {
		t.Fatalf("wake input must not warn: %q", buf.String())
	}
}

func TestAnchorDialogueAnswer_wake_input_skips_anchoring(t *testing.T) {
	// 唤醒运行不落锚点：跳过树查询与归属推导（不读 track），A 行不落、
	// 无回落 Warn——唤醒 runId 不许错锚在任何提问的 A 行上。
	repo := newAnchorFakeRepo(resumeRepoMainlineIntact()...)
	reader := &fakeTrackReader{}
	uc := biz.NewDialogueUsecase(repo)
	logger, buf := captureLogger()
	anchor := anchorDialogueAnswer(uc, reader, "grape-agent", logger)
	anchor(anchorIdentityCtx(context.Background()), wakeInput("th", taskRunWakeRunIDPrefix+"abc"))
	waitAnchor(t, repo, false)
	if len(reader.keys) != 0 {
		t.Fatalf("track reads = %d, want 0 (anchoring must be skipped)", len(reader.keys))
	}
	if strings.Contains(buf.String(), "WARN") {
		t.Fatalf("wake input must not warn: %q", buf.String())
	}
}
