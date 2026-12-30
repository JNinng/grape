package agent

// 中继装饰器（relay_runner.go）直测：逐帧原对象原序转发、缓冲自
// RUN_STARTED 起到终态帧、内层错误与身份缺失的原样直通、装配期可选能力
// 校验、Cancel / MessagesSnapshot 的暴露与委托、运行收尾回调 onEnd 的触发
// 与缺省不触发，以及背压保持（发布先于转发、不抢读消费方）与病态事件不
// 反噬转发。

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"grape/internal/agent/internal/testsupport"
	"grape/internal/agent/relay"
	"grape/internal/biz"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	aguitypes "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	aguirunner "trpc.group/trpc-go/trpc-agent-go/server/agui/runner"
)

const (
	relayTestThreadID = "th"
	relayTestRunID    = "run-1"
)

// relayStubRunner 是主 AG-UI runner 的替身：Run 交出测试驱动的事件通道，
// 可选能力按计数与固定错误响应，供断言委托。
type relayStubRunner struct {
	events    chan aguievents.Event
	err       error
	cancelErr error
	cancels   atomic.Int32
	snapshots atomic.Int32
}

func newRelayStubRunner() *relayStubRunner {
	return &relayStubRunner{events: make(chan aguievents.Event)}
}

func (r *relayStubRunner) Run(context.Context, *adapter.RunAgentInput) (<-chan aguievents.Event, error) {
	return r.events, r.err
}

func (r *relayStubRunner) Cancel(context.Context, *adapter.RunAgentInput) error {
	r.cancels.Add(1)
	return r.cancelErr
}

func (r *relayStubRunner) MessagesSnapshot(context.Context, *adapter.RunAgentInput) (<-chan aguievents.Event, error) {
	r.snapshots.Add(1)
	return nil, nil
}

// relayBareRunner 只实现 Run、不具任何可选能力：装配期必须拒绝。
type relayBareRunner struct{}

func (relayBareRunner) Run(context.Context, *adapter.RunAgentInput) (<-chan aguievents.Event, error) {
	return nil, errors.New("run is not exercised by assembly checks")
}

// relayCancelOnlyRunner 实现 Run 与 Cancel、缺 MessagesSnapshot。
type relayCancelOnlyRunner struct{ relayBareRunner }

func (relayCancelOnlyRunner) Cancel(context.Context, *adapter.RunAgentInput) error { return nil }

// relayPanickingEvent 的事件实现在序列化时 panic：病态事件经装饰器必须原
// 样转发，运行不因中继中断。
type relayPanickingEvent struct{ *aguievents.BaseEvent }

func (relayPanickingEvent) ToJSON() ([]byte, error) {
	panic("relay runner test: serialization panicked")
}

// relayIdentityCtx 注入归属者身份（等价认证中间件命中后的 ctx）。
func relayIdentityCtx() context.Context {
	return biz.WithIdentity(context.Background(), biz.Identity{TenantID: testsupport.Tenant, UserID: testsupport.OwnerID})
}

func relayInput(runID string) *adapter.RunAgentInput {
	return &adapter.RunAgentInput{
		ThreadID: relayTestThreadID,
		RunID:    runID,
		Messages: []aguitypes.Message{{ID: "u-1", Role: aguitypes.RoleUser, Content: "hi"}},
	}
}

// relayRunEvents 是一次完整运行的事件序列：RUN_STARTED 起、RUN_FINISHED 止。
func relayRunEvents(runID string) []aguievents.Event {
	return []aguievents.Event{
		aguievents.NewRunStartedEvent(relayTestThreadID, runID),
		aguievents.NewTextMessageStartEvent("m-1", aguievents.WithRole("assistant")),
		aguievents.NewTextMessageContentEvent("m-1", "甲"),
		aguievents.NewTextMessageContentEvent("m-1", "乙"),
		aguievents.NewRunFinishedEvent(relayTestThreadID, runID),
	}
}

// feedEvents 在后台把事件序列逐条送入通道后关闭（模拟框架运行的发出
// 侧）；sent 记录已完成的发送条数。
func feedEvents(ch chan<- aguievents.Event, events []aguievents.Event, sent *atomic.Int32) {
	go func() {
		for _, evt := range events {
			ch <- evt
			sent.Add(1)
		}
		close(ch)
	}()
}

func drainEvents(ch <-chan aguievents.Event) []aguievents.Event {
	var out []aguievents.Event
	for evt := range ch {
		out = append(out, evt)
	}
	return out
}

// relayPayloadsOf 把事件序列投影为 JSON 载荷字符串序列。
func relayPayloadsOf(t *testing.T, events []aguievents.Event) []string {
	t.Helper()
	out := make([]string, 0, len(events))
	for _, evt := range events {
		payload, err := evt.ToJSON()
		if err != nil {
			t.Fatalf("encode event: %v", err)
		}
		out = append(out, string(payload))
	}
	return out
}

// framePayloadsOf 把帧序列投影为载荷字符串序列。
func framePayloadsOf(frames []relay.Frame) []string {
	out := make([]string, 0, len(frames))
	for _, frame := range frames {
		out = append(out, string(frame.Payload))
	}
	return out
}

// relayFrames 读取中继里测试会话上一个运行当前的全部帧；未命中返回
// false。
func relayFrames(t *testing.T, r *relay.Relay, runID string) ([]relay.Frame, bool) {
	t.Helper()
	return relayFramesOn(t, r, relayTestThreadID, runID)
}

// relayFramesOn 读取中继里指定会话上一个运行当前的全部帧；未命中返回
// false。
func relayFramesOn(t *testing.T, r *relay.Relay, threadID, runID string) ([]relay.Frame, bool) {
	t.Helper()
	sub, ok := r.Subscribe(testsupport.OwnerUserKey(t), threadID, runID)
	if !ok {
		return nil, false
	}
	defer sub.Close()
	frames, _ := sub.Pending()
	return frames, true
}

// awaitRelayFrames 等待中继缓冲达到 count 帧（发出侧与 tee 的调度裕量）。
func awaitRelayFrames(t *testing.T, r *relay.Relay, runID string, count int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if frames, ok := relayFrames(t, r, runID); ok && len(frames) >= count {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("relay buffer did not reach %d frames within 5s", count)
}

// assertSameEvents 断言转发结果与发出序列是同一批对象、同一顺序。
func assertSameEvents(t *testing.T, got, want []aguievents.Event) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("forwarded %d events, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event %d forwarded as a different object (%v), want the identical event (%v)", i, got[i], want[i])
		}
	}
}

func TestRelayRunnerRun_forwardsEveryEventUnchangedInOrder(t *testing.T) {
	inner := newRelayStubRunner()
	teed, err := newRelayRunner(inner, relay.New(nil))
	if err != nil {
		t.Fatalf("build relay runner: %v", err)
	}
	events := relayRunEvents(relayTestRunID)

	out, err := teed.Run(relayIdentityCtx(), relayInput(relayTestRunID))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	feedEvents(inner.events, events, &atomic.Int32{})

	assertSameEvents(t, drainEvents(out), events)
}

func TestRelayRunnerRun_relaidBuffer_runsFromRunStartedToTerminal(t *testing.T) {
	inner := newRelayStubRunner()
	r := relay.New(nil)
	teed, err := newRelayRunner(inner, r)
	if err != nil {
		t.Fatalf("build relay runner: %v", err)
	}
	events := relayRunEvents(relayTestRunID)

	out, err := teed.Run(relayIdentityCtx(), relayInput(relayTestRunID))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	feedEvents(inner.events, events, &atomic.Int32{})
	drainEvents(out)

	frames, ok := relayFrames(t, r, relayTestRunID)
	if !ok {
		t.Fatal("finished run missing from relay, want whole-round buffer")
	}
	if got, want := framePayloadsOf(frames), relayPayloadsOf(t, events); !reflect.DeepEqual(got, want) {
		t.Fatalf("relaid payloads = %v, want every event from RUN_STARTED to terminal %v", got, want)
	}
	if frames[0].Terminal {
		t.Fatalf("first frame flagged terminal, want RUN_STARTED: %s", frames[0].Payload)
	}
	last := frames[len(frames)-1]
	if !last.Terminal || !strings.Contains(string(last.Payload), `"type":"RUN_FINISHED"`) {
		t.Fatalf("last frame = %s (terminal=%v), want the flagged RUN_FINISHED", last.Payload, last.Terminal)
	}
}

func TestRelayRunnerRun_innerError_returnsErrorUnchanged(t *testing.T) {
	// 内层按框架口径包装 ErrRunAlreadyExists：装饰器不得改写错误值，
	// /agui 的 409 判定依赖 errors.Is。
	innerErr := fmt.Errorf("%w: session: th", aguirunner.ErrRunAlreadyExists)
	inner := &relayStubRunner{err: innerErr}
	r := relay.New(nil)
	teed, err := newRelayRunner(inner, r)
	if err != nil {
		t.Fatalf("build relay runner: %v", err)
	}

	out, err := teed.Run(relayIdentityCtx(), relayInput(relayTestRunID))
	if !errors.Is(err, innerErr) || err != innerErr {
		t.Fatalf("run error = %v, want the inner error unchanged", err)
	}
	if out != nil {
		t.Fatalf("failed run returned a channel %v, want nil", out)
	}
	if _, ok := relayFrames(t, r, relayTestRunID); ok {
		t.Fatal("rejected run registered in relay, want no entry")
	}
}

func TestRelayRunnerRun_missingIdentity_passesThroughUnTeed(t *testing.T) {
	inner := newRelayStubRunner()
	r := relay.New(nil)
	teed, err := newRelayRunner(inner, r)
	if err != nil {
		t.Fatalf("build relay runner: %v", err)
	}

	out, err := teed.Run(context.Background(), relayInput(relayTestRunID))
	if err != nil {
		t.Fatalf("run without identity: %v", err)
	}
	// 未中继：调用方拿到的就是内层通道本身。
	if reflect.ValueOf(out).Pointer() != reflect.ValueOf(inner.events).Pointer() {
		t.Fatal("run without identity returned a wrapped channel, want the inner channel passed through")
	}
	if _, ok := relayFrames(t, r, relayTestRunID); ok {
		t.Fatal("run without identity registered in relay, want no entry")
	}
}

func TestRelayRunnerRun_innerNilChannel_passesThroughNil(t *testing.T) {
	// 内层交出空通道（框架不会产生，防御形态）：原样透传，由 SSE 服务按
	// 自己的口径处理；装饰器不得为它起一个永不关闭的转发 goroutine。
	inner := &relayStubRunner{}
	r := relay.New(nil)
	teed, err := newRelayRunner(inner, r)
	if err != nil {
		t.Fatalf("build relay runner: %v", err)
	}

	out, err := teed.Run(relayIdentityCtx(), relayInput(relayTestRunID))
	if err != nil || out != nil {
		t.Fatalf("run = (%v, %v), want (nil, nil) passed through", out, err)
	}
	if _, ok := relayFrames(t, r, relayTestRunID); ok {
		t.Fatal("run with a nil channel registered in relay, want no entry")
	}
}

func TestNewRelayRunner_innerWithoutCanceler_rejectsAssembly(t *testing.T) {
	_, err := newRelayRunner(relayBareRunner{}, relay.New(nil))
	if err == nil {
		t.Fatal("inner runner without Canceler accepted, want assembly error")
	}
	if !strings.Contains(err.Error(), "Canceler") {
		t.Fatalf("assembly error = %q, want it to name the missing Canceler", err)
	}
}

func TestNewRelayRunner_innerWithoutMessagesSnapshotter_rejectsAssembly(t *testing.T) {
	_, err := newRelayRunner(relayCancelOnlyRunner{}, relay.New(nil))
	if err == nil {
		t.Fatal("inner runner without MessagesSnapshotter accepted, want assembly error")
	}
	if !strings.Contains(err.Error(), "MessagesSnapshot") {
		t.Fatalf("assembly error = %q, want it to name the missing MessagesSnapshot", err)
	}
}

func TestNewRelayRunner_nilInnerOrRelay_rejectsAssembly(t *testing.T) {
	if _, err := newRelayRunner(nil, relay.New(nil)); err == nil {
		t.Fatal("nil inner runner accepted, want assembly error")
	}
	if _, err := newRelayRunner(newRelayStubRunner(), nil); err == nil {
		t.Fatal("nil relay accepted, want assembly error")
	}
}

func TestRelayRunnerCancel_delegatesToInner(t *testing.T) {
	innerErr := errors.New("agui: run not found: session: th")
	inner := &relayStubRunner{cancelErr: innerErr}
	teed, err := newRelayRunner(inner, relay.New(nil))
	if err != nil {
		t.Fatalf("build relay runner: %v", err)
	}
	canceler, ok := teed.(aguirunner.Canceler)
	if !ok {
		t.Fatal("decorated runner does not expose Canceler, want /agui/cancel to stay supported")
	}

	err = canceler.Cancel(relayIdentityCtx(), relayInput(relayTestRunID))
	if !errors.Is(err, innerErr) {
		t.Fatalf("cancel error = %v, want the inner error unchanged", err)
	}
	if got := inner.cancels.Load(); got != 1 {
		t.Fatalf("inner cancel calls = %d, want 1", got)
	}
}

func TestRelayRunnerMessagesSnapshot_delegatesToInner(t *testing.T) {
	inner := newRelayStubRunner()
	teed, err := newRelayRunner(inner, relay.New(nil))
	if err != nil {
		t.Fatalf("build relay runner: %v", err)
	}
	snapshotter, ok := teed.(aguirunner.MessagesSnapshotter)
	if !ok {
		t.Fatal("decorated runner does not expose MessagesSnapshotter, want /agui/history to stay supported")
	}

	if _, err := snapshotter.MessagesSnapshot(relayIdentityCtx(), relayInput(relayTestRunID)); err != nil {
		t.Fatalf("messages snapshot: %v", err)
	}
	if got := inner.snapshots.Load(); got != 1 {
		t.Fatalf("inner snapshot calls = %d, want 1", got)
	}
}

// TestRelayRunnerRun_consumerStopsReading_holdsBackpressureAndDrainsInnerToClose
// 固化背压语义：发布先于转发，tee 卡在向消费方的发送上、不抢读内侧通道
// （消费方停读即运行的事件发出侧停步）；消费方恢复后其余事件原序到达，
// 内侧通道排空到关闭。
func TestRelayRunnerRun_consumerStopsReading_holdsBackpressureAndDrainsInnerToClose(t *testing.T) {
	inner := newRelayStubRunner()
	r := relay.New(nil)
	teed, err := newRelayRunner(inner, r)
	if err != nil {
		t.Fatalf("build relay runner: %v", err)
	}
	events := relayRunEvents(relayTestRunID)

	out, err := teed.Run(relayIdentityCtx(), relayInput(relayTestRunID))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var sent atomic.Int32
	feedEvents(inner.events, events, &sent)
	first := <-out
	if first != events[0] {
		t.Fatalf("first forwarded event = %v, want %v", first, events[0])
	}

	// 第二帧已发布进缓冲：tee 此刻卡在向外转发第二帧的发送上（消费方未
	// 读），内侧至多再完成这一条发送，不得抢读第三条。
	awaitRelayFrames(t, r, relayTestRunID, 2)
	if got := sent.Load(); got > 2 {
		t.Fatalf("inner sends completed = %d, want at most 2 (tee must not read ahead of its consumer)", got)
	}

	assertSameEvents(t, drainEvents(out), events[1:])
}

func TestRelayRunnerRun_unserializableEvent_forwardedAndRunContinues(t *testing.T) {
	inner := newRelayStubRunner()
	r := relay.New(nil)
	teed, err := newRelayRunner(inner, r)
	if err != nil {
		t.Fatalf("build relay runner: %v", err)
	}
	sequence := relayRunEvents(relayTestRunID)
	events := append([]aguievents.Event{},
		sequence[0],
		relayPanickingEvent{aguievents.NewBaseEvent(aguievents.EventTypeCustom)},
		sequence[1], sequence[4])

	out, err := teed.Run(relayIdentityCtx(), relayInput(relayTestRunID))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	feedEvents(inner.events, events, &atomic.Int32{})

	assertSameEvents(t, drainEvents(out), events)
	if _, ok := relayFrames(t, r, relayTestRunID); ok {
		t.Fatal("run with an unserializable frame still replayable, want degraded to non-replayable")
	}
}

// relayEndRecord 记录 onEnd 的一次调用参数。
type relayEndRecord struct {
	userKey  string
	threadID string
	runID    string
}

func TestRelayRunnerRun_streamFinished_invokesOnEndOnceWithRunIdentity(t *testing.T) {
	inner := newRelayStubRunner()
	r := relay.New(nil)
	var mu sync.Mutex
	var calls []relayEndRecord
	signaled := make(chan struct{})
	teed, err := newRelayRunner(inner, r, withRelayRunnerOnEnd(func(userKey, threadID, runID string) {
		mu.Lock()
		calls = append(calls, relayEndRecord{userKey: userKey, threadID: threadID, runID: runID})
		mu.Unlock()
		signaled <- struct{}{}
	}))
	if err != nil {
		t.Fatalf("build relay runner: %v", err)
	}
	events := relayRunEvents(relayTestRunID)

	out, err := teed.Run(relayIdentityCtx(), relayInput(relayTestRunID))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	feedEvents(inner.events, events, &atomic.Int32{})
	assertSameEvents(t, drainEvents(out), events)

	select {
	case <-signaled:
	case <-time.After(5 * time.Second):
		t.Fatal("onEnd not invoked within 5s after the stream finished")
	}
	mu.Lock()
	defer mu.Unlock()
	// 外侧通道已关闭即 tee 主体已返回：onEnd 至此恰被调用一次。
	if len(calls) != 1 {
		t.Fatalf("onEnd calls = %d, want exactly 1", len(calls))
	}
	wantKey := testsupport.OwnerUserKey(t)
	if got := calls[0]; got.userKey != wantKey || got.threadID != relayTestThreadID || got.runID != relayTestRunID {
		t.Fatalf("onEnd args = (%s, %s, %s), want (%s, %s, %s)",
			got.userKey, got.threadID, got.runID, wantKey, relayTestThreadID, relayTestRunID)
	}
}

func TestRelayRunnerRun_withoutOnEnd_streamFinishesNormally(t *testing.T) {
	inner := newRelayStubRunner()
	r := relay.New(nil)
	teed, err := newRelayRunner(inner, r)
	if err != nil {
		t.Fatalf("build relay runner: %v", err)
	}
	events := relayRunEvents(relayTestRunID)

	out, err := teed.Run(relayIdentityCtx(), relayInput(relayTestRunID))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	feedEvents(inner.events, events, &atomic.Int32{})

	// 未注册收尾回调：流照常整轮转发、收尾，中继条目照常 End 进入保留窗。
	assertSameEvents(t, drainEvents(out), events)
	frames, ok := relayFrames(t, r, relayTestRunID)
	if !ok {
		t.Fatal("finished run missing from relay, want a normal finish without onEnd")
	}
	if len(frames) != len(events) {
		t.Fatalf("relaid frames = %d, want the whole round of %d", len(frames), len(events))
	}
}
