package agent

// 中继链路端到端：真实框架 runner（aguirunner.New）+ 中继装饰器 + Dialogue
// 端点 handler + 内存会话存储。
//
//   - 在途运行进行到一半时以 follow=true 重连：快照排除在途运行自身的消
//     息，跟流段由中继整轮重放并实时续接——与原始 SSE 消费方收到的逐条
//     一致、恰好一次、顺序相同，真实终态关流。track 落库间隔拉长到 10s：
//     运行受阻期间库里只有启动落库的事件，增量只在内存缓冲里——跟流能在
//     运行仍受阻时写出增量，即证明事件来自中继而非查库轮询。
//   - ack 续跑形态（tool 角色输入、换 runId）：缓冲自 RUN_STARTED 起紧跟
//     TOOL_CALL_RESULT，历史侧的续跑归属与整轮重放都以这两帧为首。

import (
	"context"
	"encoding/json"
	nethttp "net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"grape/internal/agent/httpapi"
	"grape/internal/agent/internal/testsupport"
	"grape/internal/agent/relay"
	"grape/internal/biz"

	aguitypes "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"github.com/jninng/trpc_agent_go_ack/acktest"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	aguirunner "trpc.group/trpc-go/trpc-agent-go/server/agui/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

const (
	relayE2EAppName = "grape-agent"
	relayE2EThread  = "th-relay"
	// relayE2EFlush 拉长 track 落库间隔：运行受阻期间增量不会落库。
	relayE2EFlush = 10 * time.Second
	// relayE2EBefore / relayE2EAfter 是放行前后的两段输出。
	relayE2EBefore = "刷新前输出段"
	relayE2EAfter  = "恢复后增量"
)

// gatedStreamModel 是分两段放行的流式替身模型：首段增量立即发出，第二段
// 与收尾等到 Release 才发——用例据此把运行停在「输出进行到一半」。
type gatedStreamModel struct {
	release     chan struct{}
	started     chan struct{}
	startOnce   sync.Once
	releaseOnce sync.Once
}

func newGatedStreamModel() *gatedStreamModel {
	return &gatedStreamModel{release: make(chan struct{}), started: make(chan struct{})}
}

func (*gatedStreamModel) Info() model.Info { return model.Info{Name: "gated-stream"} }

// Started 在首次进入模型调用时关闭：用例据此确认运行已真正进入输出阶段。
func (m *gatedStreamModel) Started() <-chan struct{} { return m.started }

func (m *gatedStreamModel) GenerateContent(ctx context.Context, _ *model.Request) (<-chan *model.Response, error) {
	m.startOnce.Do(func() { close(m.started) })
	// 通道带缓冲：运行被取消时不因无人读取而悬挂。
	ch := make(chan *model.Response, 3)
	go func() {
		defer close(ch)
		ch <- &model.Response{
			ID: "gate-1", Object: model.ObjectTypeChatCompletionChunk, IsPartial: true,
			Choices: []model.Choice{{Index: 0, Delta: model.Message{Role: model.RoleAssistant, Content: relayE2EBefore}}},
		}
		select {
		case <-m.release:
		case <-ctx.Done():
			return
		}
		stop := "stop"
		ch <- &model.Response{
			ID: "gate-1", Object: model.ObjectTypeChatCompletionChunk, IsPartial: true,
			Choices: []model.Choice{{Index: 0, Delta: model.Message{Content: relayE2EAfter}}},
		}
		ch <- &model.Response{
			ID: "gate-1", Object: model.ObjectTypeChatCompletion, Done: true,
			Choices: []model.Choice{{Index: 0, Message: model.Message{Role: model.RoleAssistant, Content: relayE2EBefore + relayE2EAfter}, FinishReason: &stop}},
		}
	}()
	return ch, nil
}

// Release 放行第二段输出（幂等；失败路径也调用，防运行悬挂）。
func (m *gatedStreamModel) Release() { m.releaseOnce.Do(func() { close(m.release) }) }

// relayE2EStack 是端到端用例的装配物：带中继装饰的 runner、对话树端点
// handler 与内存会话存储。
type relayE2EStack struct {
	teed  aguirunner.Runner
	h     *httpapi.Dialogue
	relay *relay.Relay
	sess  *inmemory.SessionService
}

// newRelayE2EStack 按生产装配口径搭链路：真实框架 runner → AG-UI runner
// （与 stack.go 同一组会话 / 身份 / 落库间隔选项）→ 中继装饰器；对话树端
// 点的快照器另建、内置跟流关闭；树为本轮的提问节点与已锚定的 A 行
// （anchor hook 在 RUN_STARTED 落 track 后即锚定，生产中途重连的常态）
// ——在途归属门控据此放行跟流。
func newRelayE2EStack(t *testing.T, llm model.Model) *relayE2EStack {
	t.Helper()
	sessSvc := inmemory.NewSessionService()
	t.Cleanup(func() { _ = sessSvc.Close() })
	coreRunner := runner.NewRunner(relayE2EAppName, llmagent.New(relayE2EAppName, llmagent.WithModel(llm)),
		runner.WithSessionService(sessSvc))
	runnerOpts := []aguirunner.Option{
		aguirunner.WithAppName(relayE2EAppName),
		aguirunner.WithSessionService(sessSvc),
		aguirunner.WithUserIDResolver(resolveUserID),
		aguirunner.WithFlushInterval(relayE2EFlush),
	}
	runRelay := relay.New(nil)
	t.Cleanup(runRelay.Close)
	teed, err := newRelayRunner(aguirunner.New(coreRunner, runnerOpts...), runRelay)
	if err != nil {
		t.Fatalf("build relay runner: %v", err)
	}
	snapshotter := aguirunner.New(coreRunner, append(runnerOpts, aguirunner.WithMessagesSnapshotFollowEnabled(false))...)
	h, err := httpapi.NewDialogue(
		biz.NewDialogueUsecase(newAnchorFakeRepo(
			&biz.DialogueNode{ThreadID: relayE2EThread, NodeID: "q1", Kind: biz.DialogueNodeKindQuestion},
			// 在途轮（run-live）已锚定进主线 A 行：在途归属门控据此放行跟流。
			&biz.DialogueNode{ThreadID: relayE2EThread, NodeID: "a1", ParentID: "q1",
				Kind: biz.DialogueNodeKindAnswer, RunID: "run-live"},
		)),
		sessSvc, snapshotter, relayE2EAppName, 5*time.Minute, runRelay)
	if err != nil {
		t.Fatalf("build dialogue handler: %v", err)
	}
	return &relayE2EStack{teed: teed, h: h, relay: runRelay, sess: sessSvc}
}

// startRun 发起一次运行并在后台排空其事件通道（等价 /agui 的写循环），
// 返回记录了每条事件载荷快照的读取函数与运行结束信号。
func (s *relayE2EStack) startRun(t *testing.T, ctx context.Context, input *adapter.RunAgentInput) (func() []string, <-chan struct{}) {
	t.Helper()
	events, err := s.teed.Run(ctx, input)
	if err != nil {
		t.Fatalf("start run: %v", err)
	}
	var mu sync.Mutex
	var payloads []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for evt := range events {
			payload, err := evt.ToJSON()
			if err != nil {
				t.Errorf("encode live event %v: %v", evt, err)
			}
			mu.Lock()
			payloads = append(payloads, string(payload))
			mu.Unlock()
		}
	}()
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), payloads...)
	}, done
}

// relaySSEFrames 抽出响应体全部 SSE data 帧。
func relaySSEFrames(body string) []string {
	var frames []string
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "data: ") {
			frames = append(frames, strings.TrimPrefix(line, "data: "))
		}
	}
	return frames
}

// relayFrameTypes 投影帧序列的事件类型序列。
func relayFrameTypes(t *testing.T, frames []string) []string {
	t.Helper()
	out := make([]string, 0, len(frames))
	for _, frame := range frames {
		var evt struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(frame), &evt); err != nil {
			t.Fatalf("parse sse frame %q: %v", frame, err)
		}
		out = append(out, evt.Type)
	}
	return out
}

// waitUntil 轮询等待条件成立（守门时限，挂死以失败暴露）。
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// awaitSignalIn 等待信号（守门时限）。
func awaitSignalIn(t *testing.T, what string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// trackPayloadsOf 读取内存会话里已落库的 AG-UI track 载荷。
func (s *relayE2EStack) trackPayloadsOf(t *testing.T, ctx context.Context) []string {
	t.Helper()
	track, err := s.sess.GetTrackEvents(ctx,
		session.Key{AppName: relayE2EAppName, UserID: testsupport.OwnerUserKey(t), SessionID: relayE2EThread}, session.Track("agui"))
	if err != nil {
		t.Fatalf("get track events: %v", err)
	}
	out := make([]string, 0, len(track.Events))
	for _, trackEvent := range track.Events {
		out = append(out, string(trackEvent.Payload))
	}
	return out
}

func TestRelayE2E_followDuringInflightRun_streamsWholeRoundFromRelayAndClosesOnRealTerminal(t *testing.T) {
	llm := newGatedStreamModel()
	t.Cleanup(llm.Release)
	s := newRelayE2EStack(t, llm)
	ctx := relayIdentityCtx()
	live, runDone := s.startRun(t, ctx, &adapter.RunAgentInput{
		ThreadID: relayE2EThread,
		RunID:    "run-live",
		Messages: []aguitypes.Message{{ID: "u-live", Role: aguitypes.RoleUser, Content: "续写这轮回答"}},
	})
	// 运行停在第一段输出之后：首段增量已进中继缓冲。
	waitUntil(t, "first output delta to reach the relay buffer", func() bool {
		frames, ok := relayFramesOn(t, s.relay, relayE2EThread, "run-live")
		return ok && slices.ContainsFunc(framePayloadsOf(frames), func(payload string) bool {
			return strings.Contains(payload, relayE2EBefore)
		})
	})

	// 重连：follow=true 的主线过滤快照 + 跟流。
	rec := &lockedRecorder{rec: httptest.NewRecorder()}
	req := httptest.NewRequest("POST", "/agui/dialogue/history", strings.NewReader(`{"threadId":"`+relayE2EThread+`","follow":true}`)).WithContext(ctx)
	followDone := make(chan struct{})
	go func() {
		defer close(followDone)
		s.h.ServeHTTP(rec, req)
	}()

	// 运行仍受阻（未放行），增量已出现在跟流响应里；此刻库里没有这段
	// 增量——只可能来自中继。
	waitUntil(t, "buffered output delta to reach the follow stream while the run is still gated", func() bool {
		_, body := rec.snapshot()
		return strings.Contains(body, relayE2EBefore)
	})
	for _, payload := range s.trackPayloadsOf(t, ctx) {
		if strings.Contains(payload, relayE2EBefore) {
			t.Fatalf("first output delta already persisted in track (flush interval not effective): %s", payload)
		}
	}

	llm.Release()
	awaitSignalIn(t, "run to finish", runDone)
	awaitSignalIn(t, "follow stream to close on the real terminal", followDone)

	_, body := rec.snapshot()
	frames := relaySSEFrames(body)
	// 快照面：合成 RUN_STARTED + MESSAGES_SNAPSHOT；在途运行自身的消息
	// 不入快照，这一轮的用户消息保留。
	if len(frames) < 3 || !strings.Contains(frames[0], `"type":"RUN_STARTED"`) || !strings.Contains(frames[0], `"runId":"dialogue-history"`) {
		t.Fatalf("follow stream does not open with the synthetic snapshot run: %v", frames)
	}
	if !strings.Contains(frames[1], `"type":"MESSAGES_SNAPSHOT"`) || !strings.Contains(frames[1], "u-live") {
		t.Fatalf("snapshot frame missing the inflight round user message: %s", frames[1])
	}
	if strings.Contains(frames[1], relayE2EBefore) {
		t.Fatalf("snapshot frame contains the inflight run's own output (must come from the follow segment only): %s", frames[1])
	}
	// 跟流面：与原始 SSE 消费方收到的逐条一致、恰好一次、顺序相同。
	livePayloads := live()
	if got := frames[2:]; !slices.Equal(got, livePayloads) {
		t.Fatalf("follow segment = %v, want exactly the live event stream %v", relayFrameTypes(t, got), relayFrameTypes(t, livePayloads))
	}
	if got := strings.Count(body, relayE2EBefore) + strings.Count(body, relayE2EAfter); got != 2 {
		t.Fatalf("output delta occurrences = %d, want 2 (each delta exactly once)", got)
	}
	// 终态：合成终态抑制，真实 RUN_FINISHED 恰好一条且是最后一帧。
	if got := strings.Count(body, `"type":"RUN_FINISHED"`); got != 1 {
		t.Fatalf("RUN_FINISHED frames = %d, want 1 (real run only)\n%s", got, body)
	}
	if !strings.Contains(frames[len(frames)-1], `"type":"RUN_FINISHED"`) || !strings.Contains(frames[len(frames)-1], `"runId":"run-live"`) {
		t.Fatalf("last frame is not the real run's RUN_FINISHED: %s", frames[len(frames)-1])
	}
}

func TestRelayE2E_ackResumeRun_relaysToolResultRightAfterRunStarted(t *testing.T) {
	s := newRelayE2EStack(t, acktest.NewScriptedModel("resume-script", acktest.Step{Text: "续跑后的回答"}))
	ctx := relayIdentityCtx()
	live, runDone := s.startRun(t, ctx, &adapter.RunAgentInput{
		ThreadID: relayE2EThread,
		RunID:    "resume-1",
		// ack 恢复路径的续跑输入：tool 角色消息，ID 即确认 ID、ToolCallID
		// 即被中断运行里待确认的工具调用。
		Messages: []aguitypes.Message{{
			ID: "confirm-call-1", Role: aguitypes.RoleTool, ToolCallID: "call-1", Name: "echo", Content: `{"status":"approved"}`,
		}},
	})
	awaitSignalIn(t, "resume run to finish", runDone)

	frames, ok := relayFramesOn(t, s.relay, relayE2EThread, "resume-1")
	if !ok {
		t.Fatal("resume run missing from relay, want whole-round buffer")
	}
	if got, want := framePayloadsOf(frames), live(); !slices.Equal(got, want) {
		t.Fatalf("relaid payloads = %v, want exactly the live stream %v", relayFrameTypes(t, got), relayFrameTypes(t, want))
	}
	types := relayFrameTypes(t, framePayloadsOf(frames))
	if len(types) < 3 || types[0] != "RUN_STARTED" || types[1] != "TOOL_CALL_RESULT" {
		t.Fatalf("resume run frames start with %v, want RUN_STARTED then TOOL_CALL_RESULT (both emitted before the run hook context exists)", types)
	}
	if last := frames[len(frames)-1]; !last.Terminal {
		t.Fatalf("last resume frame = %s, want a flagged terminal frame", last.Payload)
	}
}

// TestStack_relayDecoratedRunner_keepsFrameworkCancelAndSnapshotSupported 固
// 化装配约束：中继装饰器经 runner 工厂进入框架 SSE 服务后，服务对 runner
// 的可选能力断言必须仍成立——/agui/cancel 对不存在的运行返回框架自己的
// 404（run not found），而不是「runner does not support cancel」的 501；
// /agui/history 照常产出 MESSAGES_SNAPSHOT 快照流（501 即丢了
// MessagesSnapshot 能力）。完整 Stack 上的这两条路由原由 PG 门控套件覆
// 盖，本用例以内存会话存储守住不依赖数据库的那一半。
func TestStack_relayDecoratedRunner_keepsFrameworkCancelAndSnapshotSupported(t *testing.T) {
	repo := testsupport.NewFakeUserRepo(&biz.User{ID: testsupport.OwnerID, Status: biz.UserStatusEnabled,
		Name: "alice", Nickname: "Alice", Locale: "zh-CN"})
	s := newConfirmTestStack(t, acktest.NewScriptedModel("relay-stack", acktest.Step{Text: "你好"}), repo)
	const threadID = "th-relay-stack"

	rec := testsupport.PostJSON(t, s.h, nethttp.MethodPost, "/agui/cancel",
		`{"threadId":"`+threadID+`","runId":"run-x","messages":[]}`)
	if rec.Code != nethttp.StatusNotFound {
		t.Fatalf("cancel status = %d, want 404 (run not found; 501 means the decorated runner lost Canceler)\n%s",
			rec.Code, rec.Body.String())
	}

	types, _ := testsupport.ChatEvents(t, testsupport.StartChat(s.h, threadID, "run-1", "你好"))
	if !testsupport.HasType(types, "RUN_FINISHED") {
		t.Fatalf("run did not finish, types: %v", types)
	}
	rec = testsupport.PostJSON(t, s.h, nethttp.MethodPost, "/agui/history",
		`{"threadId":"`+threadID+`","runId":"snap-1","messages":[]}`)
	if rec.Code != nethttp.StatusOK || !strings.Contains(rec.Body.String(), "MESSAGES_SNAPSHOT") {
		t.Fatalf("history status = %d, want 200 with a snapshot stream (501 means the decorated runner lost MessagesSnapshotter)\n%s",
			rec.Code, rec.Body.String())
	}
}
