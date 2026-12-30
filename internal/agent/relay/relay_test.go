package relay

// 中继单测：缓冲自首帧起有序只增、订阅按各自游标重放并与实时帧无缝续接
// （不重叠不遗漏）、键与 runId 的隔离、终态后的保留窗（虚拟时钟驱动）、
// 内存上限与序列化失败的降级、同键替换与整体关闭；发布永不阻塞、不执行
// 订阅者工作。内存上限按字节收紧到测试尺度，上限用例不必构造 MiB 级载荷。

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"math"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
)

const (
	testUserKey  = "t-1:7"
	testThreadID = "th"
	testRunID    = "run-1"
)

// fakeClock 是保留窗定时器的替身工厂：afterFunc 只登记回调与到期时刻，
// Advance 推进虚拟时间并同步触发到期回调（回调在时钟锁外执行，与真实
// 定时器回调另起 goroutine 同形，不与调用方持有的锁重叠）。
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

// fakeTimer 是登记在 fakeClock 上的一枚定时器；live 表示尚未触发且未被
// 停止，forced 记录其回调已被强制触发过（模拟与 Stop 竞速的迟到回调）。
type fakeTimer struct {
	clock    *fakeClock
	deadline time.Time
	fn       func()
	live     bool
	forced   bool
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) afterFunc(d time.Duration, fn func()) expiryTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	tm := &fakeTimer{clock: c, deadline: c.now.Add(d), fn: fn, live: true}
	c.timers = append(c.timers, tm)
	return tm
}

// liveDelays 返回仍存活定时器的剩余延时（按登记顺序）。
func (c *fakeClock) liveDelays() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []time.Duration
	for _, tm := range c.timers {
		if tm.live {
			out = append(out, tm.deadline.Sub(c.now))
		}
	}
	return out
}

// Advance 推进虚拟时间，同步触发其间到期的回调。
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []func()
	for _, tm := range c.timers {
		if tm.live && !tm.deadline.After(c.now) {
			tm.live = false
			tm.forced = true
			due = append(due, tm.fn)
		}
	}
	c.mu.Unlock()
	for _, fn := range due {
		fn()
	}
}

// fireStopped 强制触发已停止定时器的回调：真实定时器的 Stop 拦不住已在
// 途的回调，这里补出同等的竞速形态。
func (c *fakeClock) fireStopped() {
	c.mu.Lock()
	var due []func()
	for _, tm := range c.timers {
		if !tm.live && !tm.forced {
			tm.forced = true
			due = append(due, tm.fn)
		}
	}
	c.mu.Unlock()
	for _, fn := range due {
		fn()
	}
}

func (t *fakeTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	if !t.live {
		return false
	}
	t.live = false
	return true
}

// newTestRelay 构造按给定字节上限收紧的中继，保留窗由虚拟时钟驱动。
func newTestRelay(clock *fakeClock, runCap, totalCap int) *Relay {
	return newRelay(nil, clock.afterFunc, runCap, totalCap)
}

// testTimestamp 是测试事件的固定创建时间戳。事件 JSON 带构造时刻的毫秒
// 时间戳（NewBaseEvent 取 time.Now），另建的同形事件未必逐字节相同；固定
// 它之后载荷只取决于内容，期望值才确定。
const testTimestamp = 1790000000000

// pinned 把事件的创建时间戳钉在 testTimestamp 上。
func pinned(evt aguievents.Event) aguievents.Event {
	evt.SetTimestamp(testTimestamp)
	return evt
}

func runStarted(runID string) aguievents.Event {
	return pinned(aguievents.NewRunStartedEvent(testThreadID, runID))
}

func textDelta(delta string) aguievents.Event {
	return pinned(aguievents.NewTextMessageContentEvent("m-1", delta))
}

// indexedDelta 构造载荷里带序号的文本增量（顺序断言的可识别内容）。
func indexedDelta(i int) aguievents.Event {
	return textDelta(strconv.Itoa(i))
}

func runFinished(runID string) aguievents.Event {
	return pinned(aguievents.NewRunFinishedEvent(testThreadID, runID))
}

// payloadOf 编码事件的 JSON 载荷：期望帧内容的唯一来源。
func payloadOf(t *testing.T, evt aguievents.Event) string {
	t.Helper()
	data, err := evt.ToJSON()
	if err != nil {
		t.Fatalf("encode event: %v", err)
	}
	return string(data)
}

// payloadsOfEvents 把事件序列投影为载荷字符串序列。
func payloadsOfEvents(t *testing.T, events ...aguievents.Event) []string {
	t.Helper()
	out := make([]string, 0, len(events))
	for _, evt := range events {
		out = append(out, payloadOf(t, evt))
	}
	return out
}

// payloadsOf 把帧序列投影为载荷字符串序列（断言内容与顺序）。
func payloadsOf(frames []Frame) []string {
	out := make([]string, 0, len(frames))
	for _, frame := range frames {
		out = append(out, string(frame.Payload))
	}
	return out
}

// deltaIndexOf 取出 indexedDelta 帧载荷里的序号。
func deltaIndexOf(t *testing.T, frame Frame) int {
	t.Helper()
	var payload struct {
		Delta string `json:"delta"`
	}
	if err := json.Unmarshal(frame.Payload, &payload); err != nil {
		t.Fatalf("decode delta frame %s: %v", frame.Payload, err)
	}
	i, err := strconv.Atoi(payload.Delta)
	if err != nil {
		t.Fatalf("delta %q is not an index: %v", payload.Delta, err)
	}
	return i
}

// mustSubscribe 订阅并断言命中，返回订阅。
func mustSubscribe(t *testing.T, r *Relay, userKey, threadID, runID string) *Subscription {
	t.Helper()
	sub, ok := r.Subscribe(userKey, threadID, runID)
	if !ok {
		t.Fatalf("subscribe (%s, %s, %s) missed, want hit", userKey, threadID, runID)
	}
	return sub
}

// bufferedFrames 取走订阅当前全部待读帧（断言订阅仍开放）。
func bufferedFrames(t *testing.T, sub *Subscription) []Frame {
	t.Helper()
	frames, ok := sub.Pending()
	if !ok {
		t.Fatal("Pending reported closed while draining buffered frames")
	}
	return frames
}

// completesWithin 断言 fn 在守门时限内返回：阻塞型缺陷以失败暴露而非挂死。
func completesWithin(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not complete within 5s (blocked?)", what)
	}
}

func TestRelaySubscribe_bufferedRunWithoutSubscriber_replaysAllFramesInPublishOrder(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	events := []aguievents.Event{runStarted(testRunID), textDelta("甲"), textDelta("乙")}
	for _, evt := range events {
		h.Publish(evt)
	}

	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	frames := bufferedFrames(t, sub)
	if got, want := payloadsOf(frames), payloadsOfEvents(t, events...); !reflect.DeepEqual(got, want) {
		t.Fatalf("replayed payloads = %v, want every published frame in order %v", got, want)
	}
}

func TestRelayPending_atBufferEnd_reportsOpenAndEmpty(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	bufferedFrames(t, sub)

	frames, ok := sub.Pending()
	if !ok {
		t.Fatal("open run with a drained buffer reported closed")
	}
	if len(frames) != 0 {
		t.Fatalf("frames past buffer end = %v, want none", payloadsOf(frames))
	}
}

func TestRelayPending_afterLivePublish_continuesFromOwnCursorWithoutOverlapOrGap(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	if got, want := payloadsOf(bufferedFrames(t, sub)), payloadsOfEvents(t, runStarted(testRunID)); !reflect.DeepEqual(got, want) {
		t.Fatalf("replayed payloads = %v, want %v", got, want)
	}

	h.Publish(textDelta("甲"))
	h.Publish(textDelta("乙"))
	got, want := payloadsOf(bufferedFrames(t, sub)), payloadsOfEvents(t, textDelta("甲"), textDelta("乙"))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("live frames = %v, want exactly the two new deltas (no overlap, no gap): %v", got, want)
	}
}

func TestRelaySubscribe_secondSubscriber_replaysFromSequenceZeroIndependently(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	first := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	bufferedFrames(t, first)
	h.Publish(textDelta("甲"))

	second := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	if got, want := payloadsOf(bufferedFrames(t, second)), payloadsOfEvents(t, runStarted(testRunID), textDelta("甲")); !reflect.DeepEqual(got, want) {
		t.Fatalf("late subscriber replay = %v, want whole buffer %v", got, want)
	}
	if got, want := payloadsOf(bufferedFrames(t, first)), payloadsOfEvents(t, textDelta("甲")); !reflect.DeepEqual(got, want) {
		t.Fatalf("first subscriber frames = %v, want only its own new frame %v", got, want)
	}
}

func TestRelayNotify_publishAfterDrain_wakesIdleSubscriber(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	bufferedFrames(t, sub)
	select {
	case <-sub.Notify():
		t.Fatal("notify fired before any new frame was published")
	default:
	}

	h.Publish(textDelta("甲"))
	select {
	case <-sub.Notify():
	default:
		t.Fatal("publish did not wake the idle subscriber")
	}

	bufferedFrames(t, sub)
	select {
	case <-sub.Notify():
		t.Fatal("stale notify left behind after frames were taken")
	default:
	}
}

func TestRelaySubscribe_userKeyMismatch_returnsMiss(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))

	if _, ok := r.Subscribe("t-1:8", testThreadID, testRunID); ok {
		t.Fatal("subscribe with a foreign userKey hit, want miss")
	}
}

func TestRelaySubscribe_threadIDMismatch_returnsMiss(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))

	if _, ok := r.Subscribe(testUserKey, "th-other", testRunID); ok {
		t.Fatal("subscribe with a foreign threadId hit, want miss")
	}
}

func TestRelaySubscribe_runIDMismatch_returnsMiss(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))

	if _, ok := r.Subscribe(testUserKey, testThreadID, "run-other"); ok {
		t.Fatal("subscribe with a foreign runId hit, want miss")
	}
}

func TestRelaySubscribe_withoutRun_returnsMiss(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)

	if _, ok := r.Subscribe(testUserKey, testThreadID, testRunID); ok {
		t.Fatal("subscribe on an empty relay hit, want miss")
	}
}

func TestRelaySubscribe_afterRelayClose_returnsMiss(t *testing.T) {
	clock := newFakeClock()
	r := newTestRelay(clock, 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	r.Close()

	if _, ok := r.Subscribe(testUserKey, testThreadID, testRunID); ok {
		t.Fatal("subscribe after relay close hit, want miss")
	}
}

func TestRelayActive_withoutEntry_reportsFalse(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)

	if got, ok := r.Active(testUserKey, testThreadID); ok || got != "" {
		t.Fatalf("Active on an empty relay = (%q, %v), want (\"\", false)", got, ok)
	}
}

func TestRelayActive_liveRun_reportsRunID(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))

	got, ok := r.Active(testUserKey, testThreadID)
	if !ok {
		t.Fatal("Active reported false for a live run, want true")
	}
	if got != testRunID {
		t.Fatalf("Active runID = %q, want %q", got, testRunID)
	}
}

func TestRelayActive_afterEnd_reportsFalse(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	h.End()

	if got, ok := r.Active(testUserKey, testThreadID); ok || got != "" {
		t.Fatalf("Active for a finished run in its retention window = (%q, %v), want (\"\", false)", got, ok)
	}
}

func TestRelayActive_retentionExpiredWithAttachedSubscriber_reportsFalse(t *testing.T) {
	// 到期但仍有订阅在重放：条目留在表中（expired 标记），Active 不得因
	// 条目尚在而误报在途。
	clock := newFakeClock()
	r := newTestRelay(clock, 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	bufferedFrames(t, sub)
	h.End()
	clock.Advance(relayRetention)

	if got, ok := r.Active(testUserKey, testThreadID); ok || got != "" {
		t.Fatalf("Active for an expired run retained for its subscriber = (%q, %v), want (\"\", false)", got, ok)
	}
}

func TestRelayActive_afterRelayClose_reportsFalse(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	r.Close()

	if got, ok := r.Active(testUserKey, testThreadID); ok || got != "" {
		t.Fatalf("Active after relay close = (%q, %v), want (\"\", false)", got, ok)
	}
}

func TestRelayActive_runDegradedBeyondCap_reportsFalse(t *testing.T) {
	started := runStarted(testRunID)
	r := newTestRelay(newFakeClock(), len(payloadOf(t, started)), 1<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(started)
	h.Publish(textDelta("甲"))

	if got, ok := r.Active(testUserKey, testThreadID); ok || got != "" {
		t.Fatalf("Active for a run degraded beyond the buffer cap = (%q, %v), want (\"\", false)", got, ok)
	}
}

func TestRelayActive_onNilRelay_reportsFalse(t *testing.T) {
	var r *Relay

	if got, ok := r.Active(testUserKey, testThreadID); ok || got != "" {
		t.Fatalf("nil relay Active = (%q, %v), want (\"\", false)", got, ok)
	}
}

func TestRelayEnd_schedulesExpiryAfterRetention(t *testing.T) {
	clock := newFakeClock()
	r := newTestRelay(clock, 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	if delays := clock.liveDelays(); len(delays) != 0 {
		t.Fatalf("live run scheduled expiry timers = %v, want none", delays)
	}

	h.End()
	delays := clock.liveDelays()
	if len(delays) != 1 || delays[0] != relayRetention {
		t.Fatalf("expiry timers after End = %v, want exactly one at %v", delays, relayRetention)
	}
}

func TestRelaySubscribe_finishedRunWithinRetention_replaysWholeRound(t *testing.T) {
	clock := newFakeClock()
	r := newTestRelay(clock, 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	events := []aguievents.Event{runStarted(testRunID), textDelta("甲"), runFinished(testRunID)}
	for _, evt := range events {
		h.Publish(evt)
	}
	h.End()

	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	if got, want := payloadsOf(bufferedFrames(t, sub)), payloadsOfEvents(t, events...); !reflect.DeepEqual(got, want) {
		t.Fatalf("finished run replay = %v, want whole round %v", got, want)
	}
}

func TestRelaySubscribe_finishedRunJustBeforeRetentionExpiry_stillReplays(t *testing.T) {
	clock := newFakeClock()
	r := newTestRelay(clock, 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runFinished(testRunID))
	h.End()
	clock.Advance(relayRetention - time.Nanosecond)

	if _, ok := r.Subscribe(testUserKey, testThreadID, testRunID); !ok {
		t.Fatal("finished run evicted before retention elapsed, want still replayable")
	}
}

func TestRelaySubscribe_finishedRunAfterRetention_returnsMiss(t *testing.T) {
	clock := newFakeClock()
	r := newTestRelay(clock, 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runFinished(testRunID))
	h.End()
	clock.Advance(relayRetention)

	if _, ok := r.Subscribe(testUserKey, testThreadID, testRunID); ok {
		t.Fatal("finished run still replayable after retention, want miss")
	}
}

func TestRelayPending_finishedRunDrained_reportsClosed(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	h.Publish(textDelta("甲"))
	h.End()
	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	bufferedFrames(t, sub)

	if _, ok := sub.Pending(); ok {
		t.Fatal("finished run with a drained buffer still reported open")
	}
}

func TestRelayRetentionExpiry_withAttachedSubscriber_letsItFinishReplayThenReleases(t *testing.T) {
	clock := newFakeClock()
	r := newTestRelay(clock, 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	bufferedFrames(t, sub)
	// 订阅读走首帧后运行才结束：重放尚未读完，尾帧仍在缓冲里。
	tail := []aguievents.Event{textDelta("甲"), runFinished(testRunID)}
	for _, evt := range tail {
		h.Publish(evt)
	}
	h.End()

	clock.Advance(relayRetention)
	if _, ok := r.Subscribe(testUserKey, testThreadID, testRunID); ok {
		t.Fatal("run still subscribable after retention, want miss")
	}
	// 到期不把在挂的重放拦腰截断：尾帧整段读完才终结。
	if got, want := payloadsOf(bufferedFrames(t, sub)), payloadsOfEvents(t, tail...); !reflect.DeepEqual(got, want) {
		t.Fatalf("replay after retention expiry = %v, want the remaining frames %v", got, want)
	}
	if _, ok := sub.Pending(); ok {
		t.Fatal("subscriber still open after draining a finished run")
	}
	// 最后一个订阅退订即释放：到期的缓冲不随订阅滞留。
	sub.Close()
	if r.total != 0 || len(r.runs) != 0 {
		t.Fatalf("expired run kept after its last subscriber left: total=%d runs=%d", r.total, len(r.runs))
	}
}

func TestRelayRetentionExpiry_withoutSubscribers_releasesRun(t *testing.T) {
	clock := newFakeClock()
	r := newTestRelay(clock, 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	h.End()
	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	bufferedFrames(t, sub)
	sub.Close()

	clock.Advance(relayRetention)
	if r.total != 0 || len(r.runs) != 0 {
		t.Fatalf("expired run without subscribers kept: total=%d runs=%d", r.total, len(r.runs))
	}
}

func TestRelayPending_runFinishedWithoutNewFrame_wakesIdleSubscriberAndReportsClosed(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	bufferedFrames(t, sub)
	select {
	case <-sub.Notify():
		t.Fatal("notify fired before the run ended")
	default:
	}

	h.End()
	select {
	case <-sub.Notify():
	default:
		t.Fatal("End did not wake the idle subscriber")
	}
	if _, ok := sub.Pending(); ok {
		t.Fatal("finished run without a new frame still reported open")
	}
}

func TestRelayPublish_afterEnd_isIgnored(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	h.End()
	h.Publish(textDelta("late"))

	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	if got, want := payloadsOf(bufferedFrames(t, sub)), payloadsOfEvents(t, runStarted(testRunID)); !reflect.DeepEqual(got, want) {
		t.Fatalf("buffer = %v, want only the frame published before End %v", got, want)
	}
}

func TestRelayPublish_payloadFittingRunCapExactly_isBuffered(t *testing.T) {
	started, delta := runStarted(testRunID), textDelta("甲")
	r := newTestRelay(newFakeClock(), len(payloadOf(t, started))+len(payloadOf(t, delta)), 1<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(started)
	h.Publish(delta)

	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	if got, want := payloadsOf(bufferedFrames(t, sub)), payloadsOfEvents(t, started, delta); !reflect.DeepEqual(got, want) {
		t.Fatalf("buffer = %v, want both frames filling the cap exactly %v", got, want)
	}
}

func TestRelaySubscribe_runOverRunCap_returnsMiss(t *testing.T) {
	// 上限恰为 RUN_STARTED 的载荷长度：首帧装满，任何追加都越界。
	started := runStarted(testRunID)
	r := newTestRelay(newFakeClock(), len(payloadOf(t, started)), 1<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(started)
	h.Publish(textDelta("甲"))

	if _, ok := r.Subscribe(testUserKey, testThreadID, testRunID); ok {
		t.Fatal("run over the buffer cap still replayable, want miss")
	}
}

func TestRelayPending_runOverRunCap_closesAttachedSubscriber(t *testing.T) {
	started := runStarted(testRunID)
	r := newTestRelay(newFakeClock(), len(payloadOf(t, started)), 1<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(started)
	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	bufferedFrames(t, sub)

	h.Publish(textDelta("甲"))
	if _, ok := sub.Pending(); ok {
		t.Fatal("attached subscriber still open after its run exceeded the buffer cap")
	}
}

func TestRelayPublish_afterRunOverCap_neverBlocksAndLeavesOtherRunsIntact(t *testing.T) {
	started := runStarted(testRunID)
	r := newTestRelay(newFakeClock(), len(payloadOf(t, started)), 1<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(started)
	h.Publish(textDelta("甲"))

	completesWithin(t, "publish after the run exceeded the cap", func() {
		h.Publish(textDelta("乙"))
		h.Publish(runFinished(testRunID))
		h.End()
	})
	other := r.Begin("t-1:8", testThreadID, "run-2")
	other.Publish(runStarted("run-2"))
	sub := mustSubscribe(t, r, "t-1:8", testThreadID, "run-2")
	if got, want := payloadsOf(bufferedFrames(t, sub)), payloadsOfEvents(t, runStarted("run-2")); !reflect.DeepEqual(got, want) {
		t.Fatalf("other run buffer = %v, want unaffected %v", got, want)
	}
}

func TestRelaySubscribe_runOverTotalCap_returnsMissWhileOtherRunStaysReplayable(t *testing.T) {
	startedA, startedB, delta := runStarted("run-a"), runStarted("run-b"), textDelta("甲")
	// 总上限容得下两个 RUN_STARTED，容不下再追加的一条增量。
	r := newTestRelay(newFakeClock(), 1<<20, len(payloadOf(t, startedA))+len(payloadOf(t, startedB))+len(payloadOf(t, delta))/2)
	runA := r.Begin("t-1:7", testThreadID, "run-a")
	runA.Publish(startedA)
	runB := r.Begin("t-1:8", testThreadID, "run-b")
	runB.Publish(startedB)
	runB.Publish(delta)

	if _, ok := r.Subscribe("t-1:8", testThreadID, "run-b"); ok {
		t.Fatal("run that crossed the total cap still replayable, want miss")
	}
	// 越界运行的占用随降级释放：另一运行照常追加，不被连带降级。
	runA.Publish(textDelta("乙"))
	subA := mustSubscribe(t, r, "t-1:7", testThreadID, "run-a")
	if got, want := payloadsOf(bufferedFrames(t, subA)), payloadsOfEvents(t, startedA, textDelta("乙")); !reflect.DeepEqual(got, want) {
		t.Fatalf("other run buffer = %v, want intact and still growing %v", got, want)
	}
}

func TestRelayPublish_marshalFailure_makesRunNonReplayable(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	bufferedFrames(t, sub)

	h.Publish(aguievents.NewCustomEvent("bad", aguievents.WithValue(math.NaN())))
	if _, ok := r.Subscribe(testUserKey, testThreadID, testRunID); ok {
		t.Fatal("run with an unserializable frame still replayable, want miss")
	}
	if _, ok := sub.Pending(); ok {
		t.Fatal("attached subscriber still open after an unserializable frame")
	}
}

// panickingEvent 的事件实现在序列化时 panic：中继对病态事件只降级自己，
// 绝不把 panic 抛回运行的转发 goroutine。
type panickingEvent struct{ *aguievents.BaseEvent }

func (panickingEvent) ToJSON() ([]byte, error) {
	panic("relay test: serialization panicked")
}

func TestRelayPublish_serializationPanics_makesRunNonReplayableWithoutPanicking(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	bufferedFrames(t, sub)

	completesWithin(t, "publishing an event whose serialization panics", func() {
		h.Publish(panickingEvent{aguievents.NewBaseEvent(aguievents.EventTypeCustom)})
	})
	if _, ok := r.Subscribe(testUserKey, testThreadID, testRunID); ok {
		t.Fatal("run with a panicking frame still replayable, want miss")
	}
	if _, ok := sub.Pending(); ok {
		t.Fatal("attached subscriber still open after a panicking frame")
	}
}

func TestRelayBegin_sameKeyNewRun_replacesLiveEntry(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	old := r.Begin(testUserKey, testThreadID, "run-old")
	old.Publish(runStarted("run-old"))
	oldSub := mustSubscribe(t, r, testUserKey, testThreadID, "run-old")
	bufferedFrames(t, oldSub)

	fresh := r.Begin(testUserKey, testThreadID, "run-new")
	if _, ok := oldSub.Pending(); ok {
		t.Fatal("subscriber of the replaced run still open")
	}
	if _, ok := r.Subscribe(testUserKey, testThreadID, "run-old"); ok {
		t.Fatal("replaced run still replayable, want miss")
	}
	// 旧句柄仍被其运行持有：其后续发布不得渗入新条目。
	old.Publish(textDelta("late"))
	fresh.Publish(runStarted("run-new"))
	newSub := mustSubscribe(t, r, testUserKey, testThreadID, "run-new")
	if got, want := payloadsOf(bufferedFrames(t, newSub)), payloadsOfEvents(t, runStarted("run-new")); !reflect.DeepEqual(got, want) {
		t.Fatalf("new run buffer = %v, want only its own frame %v", got, want)
	}
}

// TestRelayNew_productionDefaults_matchDocumentedEnvelope 固化文档口径：
// 保留窗 5s、单运行 32 MiB、全局 256 MiB——调整任一值须同步改注释推导。
func TestRelayNew_productionDefaults_matchDocumentedEnvelope(t *testing.T) {
	if relayRetention != 5*time.Second {
		t.Fatalf("relayRetention = %v, want 5s", relayRetention)
	}
	if relayRunBufferCap != 32<<20 {
		t.Fatalf("relayRunBufferCap = %d, want 32 MiB", relayRunBufferCap)
	}
	if relayTotalCap != 256<<20 {
		t.Fatalf("relayTotalCap = %d, want 256 MiB", relayTotalCap)
	}
	r := New(nil)
	if r.runCap != relayRunBufferCap || r.totalCap != relayTotalCap || r.retention != relayRetention {
		t.Fatalf("New defaults = (%d, %d, %v), want the documented envelope", r.runCap, r.totalCap, r.retention)
	}
}

// TestRelayExpire_callbackRacingPastReplacement_keepsNewRunIntact 模拟保
// 留窗回调与同键替换竞速：Stop 拦不住已在途的回调，迟到的回调不得删掉
// 接替的新条目。
func TestRelayExpire_callbackRacingPastReplacement_keepsNewRunIntact(t *testing.T) {
	clock := newFakeClock()
	r := newTestRelay(clock, 1<<20, 2<<20)
	old := r.Begin(testUserKey, testThreadID, "run-old")
	old.Publish(runStarted("run-old"))
	old.End()
	fresh := r.Begin(testUserKey, testThreadID, "run-new")
	fresh.Publish(runStarted("run-new"))

	clock.fireStopped()
	sub := mustSubscribe(t, r, testUserKey, testThreadID, "run-new")
	if got, want := payloadsOf(bufferedFrames(t, sub)), payloadsOfEvents(t, runStarted("run-new")); !reflect.DeepEqual(got, want) {
		t.Fatalf("new run buffer = %v, want intact %v", got, want)
	}
}

func TestRelayClose_twice_isIdempotent(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	h.End()
	r.Close()

	completesWithin(t, "second relay close", func() { r.Close() })
}

func TestRelayPublish_totalCapPressure_evictsRetainedRunBeforeDegradingLiveRun(t *testing.T) {
	startedA, startedB, delta := runStarted("run-a"), runStarted("run-b"), textDelta("甲")
	// 总上限恰容「已结束运行 A 的两帧 + 在途运行 B 的首帧」：B 再追加即越界。
	r := newTestRelay(newFakeClock(), 1<<20,
		len(payloadOf(t, startedA))+len(payloadOf(t, delta))+len(payloadOf(t, startedB)))
	runA := r.Begin("t-1:7", testThreadID, "run-a")
	runA.Publish(startedA)
	runA.Publish(delta)
	runA.End()
	runB := r.Begin("t-1:8", testThreadID, "run-b")
	runB.Publish(startedB)

	runB.Publish(delta)
	// 在途运行不被保留窗条目挤成不可重放；被弃的只有已结束的运行。
	subB := mustSubscribe(t, r, "t-1:8", testThreadID, "run-b")
	if got, want := payloadsOf(bufferedFrames(t, subB)), payloadsOfEvents(t, startedB, delta); !reflect.DeepEqual(got, want) {
		t.Fatalf("live run buffer = %v, want it to keep growing across total cap pressure %v", got, want)
	}
	if _, ok := r.Subscribe("t-1:7", testThreadID, "run-a"); ok {
		t.Fatal("retained run survived total cap pressure, want evicted first")
	}
}

func TestRelayPublish_totalCapPressure_retainedRunMidReplay_staysReadableButNotSubscribable(t *testing.T) {
	startedA, startedB, delta := runStarted("run-a"), runStarted("run-b"), textDelta("甲")
	r := newTestRelay(newFakeClock(), 1<<20,
		len(payloadOf(t, startedA))+len(payloadOf(t, delta))+len(payloadOf(t, startedB)))
	runA := r.Begin("t-1:7", testThreadID, "run-a")
	runA.Publish(startedA)
	subA := mustSubscribe(t, r, "t-1:7", testThreadID, "run-a")
	bufferedFrames(t, subA)
	runA.Publish(delta)
	runA.End()
	runB := r.Begin("t-1:8", testThreadID, "run-b")
	runB.Publish(startedB)

	runB.Publish(delta)
	// 正在重放的保留窗条目不被截断，但不再接受新订阅；腾不出余量时越界
	// 的是当前发布的运行。
	if _, ok := r.Subscribe("t-1:7", testThreadID, "run-a"); ok {
		t.Fatal("retained run still subscribable under total cap pressure, want expired")
	}
	if got, want := payloadsOf(bufferedFrames(t, subA)), payloadsOfEvents(t, delta); !reflect.DeepEqual(got, want) {
		t.Fatalf("mid-replay subscriber cut by total cap pressure: got %v, want the remaining frames %v", got, want)
	}
	if _, ok := r.Subscribe("t-1:8", testThreadID, "run-b"); ok {
		t.Fatal("run that crossed the total cap still replayable, want miss")
	}
}

func TestRelaySubscribe_onNilRelay_returnsMiss(t *testing.T) {
	var r *Relay
	if _, ok := r.Subscribe(testUserKey, testThreadID, testRunID); ok {
		t.Fatal("nil relay reported a hit, want miss")
	}
}

func TestRelayPending_returnsReadOnlyViewOfSharedBuffer(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	for i := 0; i < 3; i++ {
		h.Publish(textDelta("甲"))
	}
	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	frames := bufferedFrames(t, sub)
	// 共享缓冲的后续帧槽位紧跟在返回切片之后：订阅方误 append 会写进
	// 去，容量必须截到长度。
	if cap(frames) != len(frames) {
		t.Fatalf("returned frames have cap %d > len %d, want a read-only view of the shared buffer", cap(frames), len(frames))
	}
}

func TestRelayPublish_runOverRunCap_logsDegradation(t *testing.T) {
	var logs bytes.Buffer
	started := runStarted(testRunID)
	r := newRelay(slog.New(slog.NewTextHandler(&logs, nil)), newFakeClock().afterFunc, len(payloadOf(t, started)), 1<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(started)
	h.Publish(textDelta("甲"))

	out := logs.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "run_buffer_cap") {
		t.Fatalf("degrade warning missing from log: %q", out)
	}
	for _, want := range []string{testThreadID, testRunID} {
		if !strings.Contains(out, want) {
			t.Fatalf("degrade warning missing %q: %q", want, out)
		}
	}
	if strings.Contains(out, testUserKey) {
		t.Fatalf("degrade warning leaks userKey: %q", out)
	}
}

func TestRelayClose_closesAttachedSubscribersAndDropsEntries(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	bufferedFrames(t, sub)

	r.Close()
	if _, ok := sub.Pending(); ok {
		t.Fatal("subscriber still open after relay close")
	}
	if _, ok := r.Subscribe(testUserKey, testThreadID, testRunID); ok {
		t.Fatal("run still replayable after relay close")
	}
}

func TestRelayBegin_afterClose_returnsInertHandle(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	r.Close()

	h := r.Begin(testUserKey, testThreadID, testRunID)
	completesWithin(t, "publish and end on a closed relay", func() {
		h.Publish(runStarted(testRunID))
		h.End()
	})
	if _, ok := r.Subscribe(testUserKey, testThreadID, testRunID); ok {
		t.Fatal("run begun after relay close is replayable, want miss")
	}
}

func TestRelayPublish_subscriberNotReading_neverBlocksOrLosesFrames(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)

	const count = 500
	completesWithin(t, "publishing with a non-reading subscriber", func() {
		for i := 0; i < count; i++ {
			h.Publish(indexedDelta(i))
		}
	})

	frames := bufferedFrames(t, sub)
	if len(frames) != count+1 {
		t.Fatalf("lagging subscriber got %d frames, want %d (no frame loss)", len(frames), count+1)
	}
	for i, frame := range frames[1:] {
		if got := deltaIndexOf(t, frame); got != i {
			t.Fatalf("frame %d carries delta %d, want %d (publish order)", i+1, got, i)
		}
	}
}

func TestSubscriptionClose_reportsClosedAndStopsNotifications(t *testing.T) {
	r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
	h := r.Begin(testUserKey, testThreadID, testRunID)
	h.Publish(runStarted(testRunID))
	sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)
	bufferedFrames(t, sub)

	sub.Close()
	if _, ok := sub.Pending(); ok {
		t.Fatal("closed subscription still reported open")
	}
	h.Publish(textDelta("甲"))
	select {
	case <-sub.Notify():
		t.Fatal("closed subscription still notified")
	default:
	}
	sub.Close()
}

func TestRelayFrame_terminalEventsAreFlagged(t *testing.T) {
	cases := []struct {
		name string
		evt  aguievents.Event
		want bool
	}{
		{"RUN_STARTED", runStarted(testRunID), false},
		{"TEXT_MESSAGE_CONTENT", textDelta("甲"), false},
		{"RUN_FINISHED", runFinished(testRunID), true},
		{"RUN_ERROR", aguievents.NewRunErrorEvent("boom", aguievents.WithRunID(testRunID)), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newTestRelay(newFakeClock(), 1<<20, 2<<20)
			h := r.Begin(testUserKey, testThreadID, testRunID)
			h.Publish(tc.evt)
			sub := mustSubscribe(t, r, testUserKey, testThreadID, testRunID)

			frames := bufferedFrames(t, sub)
			if len(frames) != 1 || string(frames[0].Payload) != payloadOf(t, tc.evt) {
				t.Fatalf("buffer = %v, want exactly the published frame", payloadsOf(frames))
			}
			if frames[0].Terminal != tc.want {
				t.Fatalf("Terminal = %v, want %v", frames[0].Terminal, tc.want)
			}
		})
	}
}

func TestRelay_concurrentRunsAndSubscribers_keepEachStreamGapless(t *testing.T) {
	const (
		runs   = 8
		perRun = 300
	)
	r := newTestRelay(newFakeClock(), 1<<20, 16<<20)

	var wg sync.WaitGroup
	for i := 0; i < runs; i++ {
		userKey := "t-1:" + strconv.Itoa(i+1)
		h := r.Begin(userKey, testThreadID, testRunID)
		sub := mustSubscribe(t, r, userKey, testThreadID, testRunID)

		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < perRun; j++ {
				h.Publish(indexedDelta(j))
			}
			h.End()
		}()
		go func() {
			defer wg.Done()
			seen := 0
			for {
				frames, ok := sub.Pending()
				for _, frame := range frames {
					if got := deltaIndexOf(t, frame); got != seen {
						t.Errorf("stream out of order: delta %d at position %d", got, seen)
						return
					}
					seen++
				}
				if !ok {
					if seen != perRun {
						t.Errorf("read %d frames, want %d", seen, perRun)
					}
					return
				}
				if len(frames) == 0 {
					select {
					case <-sub.Notify():
					case <-time.After(5 * time.Second):
						t.Errorf("subscriber not woken within 5s after %d frames", seen)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}
