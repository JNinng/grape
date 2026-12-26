package httpapi

// 中继跟流路径的直测：followRun 的中继命中 / 回落两条路径（回落即既有的
// 条数基线查库轮询，一次也不多读库）、中继在一帧写出前丢失条目时切回查
// 库路、已写出部分帧才丢失时以合成 RUN_ERROR 收口；以及中继驱动
// relayFollowLoop 的契约——自 RUN_STARTED 整轮重放并与实时帧按序号衔接
// （恰好一次）、终态帧写出即关流、空闲心跳、ctx 取消退订、订阅被中继关
// 闭、写失败与防御性截止，各出口的收尾形态。驱动以真实中继驱动（Begin /
// Publish 由测试在另一 goroutine 推进），空闲间隔与截止按参数收紧到测试
// 尺度。

import (
	"context"
	nethttp "net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"grape/internal/agent/identity"
	"grape/internal/agent/relay"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

const (
	relayTestAppName  = "grape-agent"
	relayTestThreadID = "th"
	relayTestRunID    = "run-1"
	// relayIdleLong 让心跳永不插队：只关心帧序列的用例用它。
	relayIdleLong = 10 * time.Second
	// relayTTLlong 是不设防的跟流截止：收束由用例自己驱动的事件提供。
	relayTTLlong = 30 * time.Second
)

// trackCountingSessions 包装内存会话存储并计数 track 读取次数：跟流是否回
// 落查库的观察点。
type trackCountingSessions struct {
	*inmemory.SessionService
	trackReads atomic.Int32
}

func (s *trackCountingSessions) GetTrackEvents(ctx context.Context, key session.Key, track session.Track, opts ...session.Option) (*session.TrackEvents, error) {
	s.trackReads.Add(1)
	return s.SessionService.GetTrackEvents(ctx, key, track, opts...)
}

// payloadStringsOf 把事件序列投影为 JSON 载荷字符串序列（期望帧内容）。
func payloadStringsOf(t *testing.T, events ...aguievents.Event) []string {
	t.Helper()
	payloads := trackPayloads(t, events...)
	out := make([]string, 0, len(payloads))
	for _, trackEvent := range payloads {
		out = append(out, string(trackEvent.Payload))
	}
	return out
}

// relayRoundEvents 是一轮完整运行的帧序列：RUN_STARTED 起、RUN_FINISHED 止。
func relayRoundEvents(delta string) []aguievents.Event {
	return []aguievents.Event{
		aguievents.NewRunStartedEvent(relayTestThreadID, relayTestRunID),
		aguievents.NewTextMessageContentEvent("m-1", delta),
		aguievents.NewRunFinishedEvent(relayTestThreadID, relayTestRunID),
	}
}

func relayTestUserKey(t *testing.T) string {
	t.Helper()
	userKey, err := identity.EncodeUserKey("tenant-a", 7)
	if err != nil {
		t.Fatalf("encode user key: %v", err)
	}
	return userKey
}

// seedRelayRun 在中继里登记一个运行并发布给定事件，返回句柄供用例继续
// 发布或结束该运行。
func seedRelayRun(t *testing.T, r *relay.Relay, runID string, events ...aguievents.Event) relay.Handle {
	t.Helper()
	h := r.Begin(relayTestUserKey(t), relayTestThreadID, runID)
	for _, evt := range events {
		h.Publish(evt)
	}
	return h
}

// mustRelaySubscribe 订阅在途运行并断言命中。
func mustRelaySubscribe(t *testing.T, r *relay.Relay, runID string) *relay.Subscription {
	t.Helper()
	sub, ok := r.Subscribe(relayTestUserKey(t), relayTestThreadID, runID)
	if !ok {
		t.Fatalf("subscribe on run %s missed, want hit", runID)
	}
	return sub
}

// newTrackSeededDialogue 组装带内存会话存储的端点装配物：track 里只有启
// 动落库的 RUN_STARTED（其后的输出尚未落库），返回该事件对象、track 读
// 取计数器。r 传 nil 即未装配中继的纯查库形态（接口类型，避免类型化空
// 指针被当成已装配）。
func newTrackSeededDialogue(t *testing.T, r RunRelay) (*Dialogue, *trackCountingSessions, aguievents.Event) {
	t.Helper()
	sessSvc := inmemory.NewSessionService()
	t.Cleanup(func() { _ = sessSvc.Close() })
	sessions := &trackCountingSessions{SessionService: sessSvc}
	sess, err := sessSvc.CreateSession(context.Background(),
		session.Key{AppName: relayTestAppName, UserID: relayTestUserKey(t), SessionID: relayTestThreadID}, nil)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	started := aguievents.NewRunStartedEvent(relayTestThreadID, relayTestRunID)
	appendTrack(t, context.Background(), sessSvc, sess, time.Now().UTC().Add(-time.Minute), started)
	return &Dialogue{sessions: sessions, relay: r, appName: relayTestAppName, followTTL: 5 * time.Minute}, sessions, started
}

// appendSettledRound 往会话 track 追加增量和终态：回落路径首次拉取即重放
// 到终态并关流。
func appendSettledRound(t *testing.T, sessions *trackCountingSessions, events ...aguievents.Event) {
	t.Helper()
	sess, err := sessions.GetSession(context.Background(),
		session.Key{AppName: relayTestAppName, UserID: relayTestUserKey(t), SessionID: relayTestThreadID})
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	appendTrack(t, context.Background(), sessions.SessionService, sess, time.Now().UTC(), events...)
}

// runFollow 执行 followRun（在途运行为 relayTestRunID，基线为 track 首条）
// 并等待其收束，返回响应记录器——挂死以失败暴露而非拖垮整套测试。
func runFollow(t *testing.T, s *Dialogue) *syncSSERecorder {
	t.Helper()
	rec := newSyncSSERecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.followRun(rec, httptest.NewRequest(nethttp.MethodPost, "/", nil), relayTestThreadID, relayTestUserKey(t),
			activeRun{runID: relayTestRunID})
	}()
	awaitHandler(t, done, rec, 10*time.Second)
	return rec
}

func TestFollowRun_relayNil_fallsBackToTrackPolling(t *testing.T) {
	s, sessions, started := newTrackSeededDialogue(t, nil)
	events := relayRoundEvents("db-delta")
	appendSettledRound(t, sessions, events[1], events[2])

	rec := runFollow(t, s)

	if got := sessions.trackReads.Load(); got != 1 {
		t.Fatalf("track reads = %d, want 1 (immediate fetch replays until the terminal)", got)
	}
	// 期望取自真正落 track 的事件对象：事件 JSON 带创建时间戳，另建的
	// 同形事件未必逐字节相同。
	if got, want := sseDataFrames(rec.body()), payloadStringsOf(t, started, events[1], events[2]); !slices.Equal(got, want) {
		t.Fatalf("follow frames = %v, want the whole round from track %v", got, want)
	}
}

func TestFollowRun_relayMiss_fallsBackToTrackPolling(t *testing.T) {
	runRelay := relay.New(nil)
	t.Cleanup(runRelay.Close)
	// 中继里只有同一会话上的另一个运行：runId 不符即未命中。
	seedRelayRun(t, runRelay, "run-other", aguievents.NewRunStartedEvent(relayTestThreadID, "run-other"))
	s, sessions, started := newTrackSeededDialogue(t, runRelay)
	events := relayRoundEvents("db-delta")
	appendSettledRound(t, sessions, events[1], events[2])

	rec := runFollow(t, s)

	if got := sessions.trackReads.Load(); got != 1 {
		t.Fatalf("track reads = %d, want 1 (relay miss falls back to track polling)", got)
	}
	if got, want := sseDataFrames(rec.body()), payloadStringsOf(t, started, events[1], events[2]); !slices.Equal(got, want) {
		t.Fatalf("follow frames = %v, want the whole round from track %v", got, want)
	}
}

func TestFollowRun_relayHit_streamsFromRelayWithoutReadingTrack(t *testing.T) {
	runRelay := relay.New(nil)
	t.Cleanup(runRelay.Close)
	s, sessions, _ := newTrackSeededDialogue(t, runRelay)
	events := relayRoundEvents("relay-delta")
	seedRelayRun(t, runRelay, relayTestRunID, events...)

	rec := runFollow(t, s)

	if got := sessions.trackReads.Load(); got != 0 {
		t.Fatalf("track reads = %d, want 0 (relay hit never polls the track)", got)
	}
	if got, want := sseDataFrames(rec.body()), payloadStringsOf(t, events...); !slices.Equal(got, want) {
		t.Fatalf("follow frames = %v, want the whole round from the relay buffer %v", got, want)
	}
}

// startRelayFollow 在后台跑中继跟流驱动，返回其收尾形态（缓冲 1，驱动结
// 束即送出）。
func startRelayFollow(ctx context.Context, rec *syncSSERecorder, sub *relay.Subscription, idle, ttl time.Duration) <-chan relayOutcome {
	done := make(chan relayOutcome, 1)
	go func() {
		done <- relayFollowLoop(ctx, rec, rec, sub, idle, ttl)
	}()
	return done
}

// awaitSignal 等待后台驱动结束并返回其收尾形态（守门时限，挂死以失败暴
// 露）。
func awaitSignal(t *testing.T, done <-chan relayOutcome, rec *syncSSERecorder) relayOutcome {
	t.Helper()
	select {
	case outcome := <-done:
		return outcome
	case <-time.After(10 * time.Second):
		t.Fatalf("relay follow did not finish within 10s, body so far: %s", rec.body())
		return 0
	}
}

func TestRelayFollowLoop_replaysBufferThenContinuesLiveFramesExactlyOnceInOrder(t *testing.T) {
	runRelay := relay.New(nil)
	t.Cleanup(runRelay.Close)
	started := aguievents.NewRunStartedEvent(relayTestThreadID, relayTestRunID)
	before := aguievents.NewTextMessageContentEvent("m-1", "刷新前输出段")
	h := seedRelayRun(t, runRelay, relayTestRunID, started, before)
	sub := mustRelaySubscribe(t, runRelay, relayTestRunID)
	rec := newSyncSSERecorder()

	done := startRelayFollow(context.Background(), rec, sub, relayIdleLong, relayTTLlong)
	// 已缓冲的帧先经重放写出；其后发布的帧经实时续接到达。
	rec.awaitBodyContains(t, "刷新前输出段")
	after := aguievents.NewTextMessageContentEvent("m-1", "恢复后增量")
	finished := aguievents.NewRunFinishedEvent(relayTestThreadID, relayTestRunID)
	h.Publish(after)
	h.Publish(finished)
	if outcome := awaitSignal(t, done, rec); outcome != relayOutcomeTerminal {
		t.Fatalf("follow outcome = %d, want %d (real terminal written)", outcome, relayOutcomeTerminal)
	}

	want := payloadStringsOf(t, started, before, after, finished)
	if got := sseDataFrames(rec.body()); !slices.Equal(got, want) {
		t.Fatalf("follow frames = %v, want every frame exactly once in order %v", got, want)
	}
	if _, ok := sub.Pending(); ok {
		t.Fatal("subscription still open after the loop returned, want unsubscribed")
	}
}

func TestRelayFollowLoop_terminalFrame_closesStreamRightAfterIt(t *testing.T) {
	terminal := map[string]aguievents.Event{
		"RUN_FINISHED": aguievents.NewRunFinishedEvent(relayTestThreadID, relayTestRunID),
		"RUN_ERROR":    aguievents.NewRunErrorEvent("boom", aguievents.WithRunID(relayTestRunID)),
	}
	for name, term := range terminal {
		t.Run(name, func(t *testing.T) {
			runRelay := relay.New(nil)
			t.Cleanup(runRelay.Close)
			started := aguievents.NewRunStartedEvent(relayTestThreadID, relayTestRunID)
			// 终态之后仍有缓冲帧（防御形态）：写出终态即关流，不得续写。
			seedRelayRun(t, runRelay, relayTestRunID, started, term,
				aguievents.NewTextMessageContentEvent("m-1", "after-terminal"))
			sub := mustRelaySubscribe(t, runRelay, relayTestRunID)
			rec := newSyncSSERecorder()

			done := startRelayFollow(context.Background(), rec, sub, relayIdleLong, relayTTLlong)
			awaitSignal(t, done, rec)

			if got, want := sseDataFrames(rec.body()), payloadStringsOf(t, started, term); !slices.Equal(got, want) {
				t.Fatalf("follow frames = %v, want the stream to stop right after the terminal %v", got, want)
			}
		})
	}
}

func TestRelayFollowLoop_idle_writesPingComment(t *testing.T) {
	runRelay := relay.New(nil)
	t.Cleanup(runRelay.Close)
	h := seedRelayRun(t, runRelay, relayTestRunID)
	sub := mustRelaySubscribe(t, runRelay, relayTestRunID)
	rec := newSyncSSERecorder()

	done := startRelayFollow(context.Background(), rec, sub, 20*time.Millisecond, relayTTLlong)
	rec.awaitBodyContains(t, ": ping")
	finished := aguievents.NewRunFinishedEvent(relayTestThreadID, relayTestRunID)
	h.Publish(finished)
	awaitSignal(t, done, rec)

	body := rec.body()
	if got, want := sseDataFrames(body), payloadStringsOf(t, finished); !slices.Equal(got, want) {
		t.Fatalf("follow frames = %v, want only the terminal %v", got, want)
	}
	if strings.Index(body, ": ping") > strings.Index(body, `"type":"RUN_FINISHED"`) {
		t.Fatalf("heartbeat must precede the terminal frame:\n%s", body)
	}
}

func TestRelayFollowLoop_ctxCanceled_returnsAndUnsubscribes(t *testing.T) {
	runRelay := relay.New(nil)
	t.Cleanup(runRelay.Close)
	seedRelayRun(t, runRelay, relayTestRunID, aguievents.NewRunStartedEvent(relayTestThreadID, relayTestRunID))
	sub := mustRelaySubscribe(t, runRelay, relayTestRunID)
	rec := newSyncSSERecorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := startRelayFollow(ctx, rec, sub, relayIdleLong, relayTTLlong)
	rec.awaitBodyContains(t, `"type":"RUN_STARTED"`)
	cancel()
	if outcome := awaitSignal(t, done, rec); outcome != relayOutcomeGone {
		t.Fatalf("follow outcome = %d, want %d (client gone)", outcome, relayOutcomeGone)
	}

	if _, ok := sub.Pending(); ok {
		t.Fatal("subscription still open after the client went away, want unsubscribed")
	}
}

func TestRelayFollowLoop_subscriptionClosedByRelay_returnsWithoutTerminal(t *testing.T) {
	runRelay := relay.New(nil)
	started := aguievents.NewRunStartedEvent(relayTestThreadID, relayTestRunID)
	seedRelayRun(t, runRelay, relayTestRunID, started)
	sub := mustRelaySubscribe(t, runRelay, relayTestRunID)
	rec := newSyncSSERecorder()

	done := startRelayFollow(context.Background(), rec, sub, relayIdleLong, relayTTLlong)
	rec.awaitBodyContains(t, `"type":"RUN_STARTED"`)
	runRelay.Close()
	if outcome := awaitSignal(t, done, rec); outcome != relayOutcomeCut {
		t.Fatalf("follow outcome = %d, want %d (frames written, no terminal)", outcome, relayOutcomeCut)
	}

	if got, want := sseDataFrames(rec.body()), payloadStringsOf(t, started); !slices.Equal(got, want) {
		t.Fatalf("follow frames = %v, want only the frames delivered before the relay closed %v", got, want)
	}
}

func TestRelayFollowLoop_subscriptionClosedBeforeAnyFrame_reportsEmpty(t *testing.T) {
	runRelay := relay.New(nil)
	seedRelayRun(t, runRelay, relayTestRunID)
	sub := mustRelaySubscribe(t, runRelay, relayTestRunID)
	rec := newSyncSSERecorder()
	runRelay.Close()

	outcome := relayFollowLoop(context.Background(), rec, rec, sub, relayIdleLong, relayTTLlong)
	if outcome != relayOutcomeEmpty {
		t.Fatalf("follow outcome = %d, want %d (nothing written, caller may fall back to track polling)", outcome, relayOutcomeEmpty)
	}
	if got := sseDataFrames(rec.body()); len(got) != 0 {
		t.Fatalf("follow wrote frames after the relay closed: %v", got)
	}
}

func TestRelayFollowLoop_runFinishedWithoutTerminal_returnsAfterDrain(t *testing.T) {
	runRelay := relay.New(nil)
	t.Cleanup(runRelay.Close)
	started := aguievents.NewRunStartedEvent(relayTestThreadID, relayTestRunID)
	delta := aguievents.NewTextMessageContentEvent("m-1", "尾帧")
	h := seedRelayRun(t, runRelay, relayTestRunID, started, delta)
	h.End()
	sub := mustRelaySubscribe(t, runRelay, relayTestRunID)
	rec := newSyncSSERecorder()

	done := startRelayFollow(context.Background(), rec, sub, relayIdleLong, relayTTLlong)
	if outcome := awaitSignal(t, done, rec); outcome != relayOutcomeCut {
		t.Fatalf("follow outcome = %d, want %d (run ended without a terminal frame)", outcome, relayOutcomeCut)
	}

	if got, want := sseDataFrames(rec.body()), payloadStringsOf(t, started, delta); !slices.Equal(got, want) {
		t.Fatalf("follow frames = %v, want the buffered frames drained %v", got, want)
	}
	if strings.Contains(rec.body(), ": ping") {
		t.Fatalf("a finished run must close the stream, not idle on heartbeats:\n%s", rec.body())
	}
}

func TestRelayFollowLoop_writeFailure_returnsAndUnsubscribes(t *testing.T) {
	runRelay := relay.New(nil)
	t.Cleanup(runRelay.Close)
	seedRelayRun(t, runRelay, relayTestRunID, relayRoundEvents("delta")...)
	sub := mustRelaySubscribe(t, runRelay, relayTestRunID)
	rec := newSyncSSERecorder()
	rec.failAt = 2

	done := startRelayFollow(context.Background(), rec, sub, relayIdleLong, relayTTLlong)
	if outcome := awaitSignal(t, done, rec); outcome != relayOutcomeGone {
		t.Fatalf("follow outcome = %d, want %d (write failed)", outcome, relayOutcomeGone)
	}

	if _, ok := sub.Pending(); ok {
		t.Fatal("subscription still open after the write failed, want unsubscribed")
	}
	if strings.Contains(rec.body(), `"type":"RUN_FINISHED"`) {
		t.Fatalf("stream continued past the failed write:\n%s", rec.body())
	}
}

func TestRelayFollowLoop_withoutTerminal_returnsAtDeadline(t *testing.T) {
	runRelay := relay.New(nil)
	t.Cleanup(runRelay.Close)
	seedRelayRun(t, runRelay, relayTestRunID)
	sub := mustRelaySubscribe(t, runRelay, relayTestRunID)
	rec := newSyncSSERecorder()
	const ttl = 80 * time.Millisecond

	start := time.Now()
	outcome := relayFollowLoop(context.Background(), rec, rec, sub, relayIdleLong, ttl)
	if elapsed := time.Since(start); elapsed < ttl {
		t.Fatalf("follow returned after %v, want at least the %v deadline", elapsed, ttl)
	}
	// 截止前一帧未写：调用方可切回查库路。
	if outcome != relayOutcomeEmpty {
		t.Fatalf("follow outcome = %d, want %d (deadline reached before any frame)", outcome, relayOutcomeEmpty)
	}
	if _, ok := sub.Pending(); ok {
		t.Fatal("subscription still open after the deadline, want unsubscribed")
	}
}

// closingOnSubscribeRelay 命中后立即关闭中继：订阅在写出任何帧之前就被收
// 走（条目脱离），模拟 followRun 订阅与重放之间条目被腾挪 / 替换的形态。
type closingOnSubscribeRelay struct{ *relay.Relay }

func (c closingOnSubscribeRelay) Subscribe(userKey, threadID, runID string) (*relay.Subscription, bool) {
	sub, ok := c.Relay.Subscribe(userKey, threadID, runID)
	c.Relay.Close()
	return sub, ok
}

func TestFollowRun_relayLostBeforeFirstFrame_fallsBackToTrackPolling(t *testing.T) {
	runRelay := relay.New(nil)
	t.Cleanup(runRelay.Close)
	seedRelayRun(t, runRelay, relayTestRunID, relayRoundEvents("relay-delta")...)
	s, sessions, started := newTrackSeededDialogue(t, closingOnSubscribeRelay{runRelay})
	events := relayRoundEvents("db-delta")
	appendSettledRound(t, sessions, events[1], events[2])

	rec := runFollow(t, s)

	if got := sessions.trackReads.Load(); got != 1 {
		t.Fatalf("track reads = %d, want 1 (relay lost the run before any frame was written, follow falls back)", got)
	}
	if got, want := sseDataFrames(rec.body()), payloadStringsOf(t, started, events[1], events[2]); !slices.Equal(got, want) {
		t.Fatalf("follow frames = %v, want the whole round from track %v", got, want)
	}
}

// cutAfterFirstFrameRecorder 在首帧写出时触发 onFirstFrame：模拟条目在重
// 放途中被中继收走。
type cutAfterFirstFrameRecorder struct {
	*syncSSERecorder
	once         sync.Once
	onFirstFrame func()
}

func (c *cutAfterFirstFrameRecorder) Write(p []byte) (int, error) {
	n, err := c.syncSSERecorder.Write(p)
	if strings.HasPrefix(string(p), "data: ") {
		c.once.Do(c.onFirstFrame)
	}
	return n, err
}

func TestFollowRun_relayLostAfterFrames_writesTerminalErrorWithoutFallingBack(t *testing.T) {
	runRelay := relay.New(nil)
	t.Cleanup(runRelay.Close)
	started := aguievents.NewRunStartedEvent(relayTestThreadID, relayTestRunID)
	delta := aguievents.NewTextMessageContentEvent("m-1", "中断前增量")
	seedRelayRun(t, runRelay, relayTestRunID, started, delta)
	s, sessions, _ := newTrackSeededDialogue(t, runRelay)
	rec := &cutAfterFirstFrameRecorder{syncSSERecorder: newSyncSSERecorder(), onFirstFrame: runRelay.Close}

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.followRun(rec, httptest.NewRequest(nethttp.MethodPost, "/", nil), relayTestThreadID, relayTestUserKey(t),
			activeRun{runID: relayTestRunID})
	}()
	awaitHandler(t, done, rec.syncSSERecorder, 10*time.Second)

	frames := sseDataFrames(rec.body())
	want := payloadStringsOf(t, started, delta)
	if len(frames) != len(want)+1 || !slices.Equal(frames[:len(want)], want) {
		t.Fatalf("follow frames = %v, want the frames written before the cut %v plus a terminal", frames, want)
	}
	// 已转发的帧不能重发：不切回查库（会重复），以合成 RUN_ERROR 收口。
	last := frames[len(frames)-1]
	if !strings.Contains(last, `"type":"RUN_ERROR"`) || !strings.Contains(last, relayInterruptedMessage) {
		t.Fatalf("cut follow stream must end with the synthetic RUN_ERROR, got %s", last)
	}
	if got := sessions.trackReads.Load(); got != 0 {
		t.Fatalf("track reads = %d, want 0 (falling back after frames were written would duplicate them)", got)
	}
}
