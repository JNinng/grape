// Package relay 是在途运行的进程内事件中继：把主 AG-UI runner 的事件流自
// RUN_STARTED 起整轮缓冲在内存，供刷新/断连后的跟流请求
// （/dialogue/history follow=true）整轮重放并实时续接，取代按条数 diff 的
// 查库轮询。
//
// 只是进程内的带锁 map（与根包的 runGate 同属进程内内存态），不落库、不
// 跨实例：运行结束即进入保留窗，到期不再接受新订阅、在挂订阅读完即释放；
// 跨实例与重启后的跟流请求订阅不到，由调用方回落查库。键为 userKey +
// threadID，条目携带 runId——订阅校验三者全等才命中，杜绝跨租户、跨会话
// 串流。
//
// 缓冲存序列化后的 JSON 载荷而非事件对象：框架 Run 的事件通道把事件所有
// 权移交接收方，原始 SSE 消费方拿到的是同一批对象、可能就地改写。订阅者
// 共享同一份只增缓冲、各持游标：发布只做追加与非阻塞唤醒，绝不执行订阅
// 者工作；慢订阅者按自己的节奏落后读取，不丢帧也不拖慢运行。
package relay

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
)

const (
	// relayRetention 是运行结束后的缓冲保留窗：覆盖终态已发、track 收尾
	// 落库尚未可见的间隙（track 按 flushInterval 批量落库并在运行收尾
	// 时落盘）——落在窗内的重连可整轮重放并立即收口，不必再轮询等待终
	// 态落库。
	relayRetention = 5 * time.Second

	// relayRunBufferCap 是单个运行缓冲的字节上限。推导：单次运行输出
	// ≤ 4096 max tokens ×（1 + 8 轮工具迭代）≈ 3.7 万条增量事件，每条
	// JSON ≈ 0.3–0.4 KB，合计 ≈ 15 MB；32 MiB 留有一倍余量，只有病态运
	// 行（超长工具结果、异常分片）才会触顶。
	relayRunBufferCap = 32 << 20

	// relayTotalCap 是全部在途缓冲的字节总上限，取单运行上限的 8 倍。
	// 运行并发门控缺省关闭（每身份不限在途数），总上限因此是中继内存
	// 的硬边界：按单运行 32 MiB 的病态上限计，同时 8 个病态运行在途即
	// 触顶。触顶时先弃已结束运行的保留窗条目，仍放不下才让当前运行转
	// 不可重放（跟流回落查库），内存不被在途运行数放大。
	relayTotalCap = 256 << 20
)

// expiryTimer 是保留窗定时器的最小面（*time.Timer 满足；测试注入替身）。
type expiryTimer interface {
	Stop() bool
}

// runKey 是条目键：userKey + threadID。
type runKey struct {
	userKey  string
	threadID string
}

// Frame 是缓冲中的一帧：Payload 为事件的 JSON 载荷（原样可写 SSE data
// 帧），Terminal 标记其为运行终态（RUN_FINISHED / RUN_ERROR）。载荷属于
// 中继的共享缓冲，订阅者只读、不得改写。
type Frame struct {
	Payload  json.RawMessage
	Terminal bool
}

// entry 是一个运行的缓冲条目：frames 自运行首帧起有序只增，下标即序号。
type entry struct {
	runID  string
	frames []Frame
	bytes  int
	// done：End 已调用（运行结束，不再追加），进入保留窗。
	done bool
	// expired：保留窗已到（或总上限腾挪时被弃），不再接受新订阅；仍有订
	// 阅在重放时缓冲留到它们读完才释放。
	expired bool
	// detached：条目已脱离中继（降级、被同键新运行替换、保留到期或整体
	// 关闭），缓冲已释放；其句柄的后续 Publish / End 空转。
	detached bool
	subs     map[*Subscription]struct{}
	expiry   expiryTimer
}

// Relay 是在途运行的中继表。全部状态由单把互斥锁守护：发布、订阅与
// 保留到期只做内存操作，锁内不等待任何外部事件。Close 后不再接纳运行，
// 订阅一律未命中。
type Relay struct {
	logger    *slog.Logger
	afterFunc func(time.Duration, func()) expiryTimer
	retention time.Duration
	runCap    int
	totalCap  int

	mu     sync.Mutex
	runs   map[runKey]*entry
	total  int
	closed bool
}

// New 构造中继：保留窗与内存上限取生产缺省，logger 非 nil 时记录缓冲
// 降级（nil 即不记录）。
func New(logger *slog.Logger) *Relay {
	return newRelay(logger, realAfterFunc, relayRunBufferCap, relayTotalCap)
}

func realAfterFunc(d time.Duration, fn func()) expiryTimer {
	return time.AfterFunc(d, fn)
}

func newRelay(logger *slog.Logger, afterFunc func(time.Duration, func()) expiryTimer, runCap, totalCap int) *Relay {
	return &Relay{
		logger:    logger,
		afterFunc: afterFunc,
		retention: relayRetention,
		runCap:    runCap,
		totalCap:  totalCap,
		runs:      make(map[runKey]*entry),
	}
}

// Handle 是运行的中继句柄：Begin 取得，tee 每收到一条事件调 Publish，
// 运行事件通道关闭后调 End。零值句柄（中继已关闭时的 Begin 返回值）一
// 切空转，调用方无需判空。
type Handle struct {
	r     *Relay
	key   runKey
	entry *entry
}

// Begin 登记一个运行的缓冲条目并返回其句柄。同键仍有在途条目时（框架
// 禁止同会话并发运行，防御性处理）：旧条目连同其订阅立即关闭、被替换。
func (r *Relay) Begin(userKey, threadID, runID string) Handle {
	key := runKey{userKey: userKey, threadID: threadID}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return Handle{}
	}
	if stale := r.runs[key]; stale != nil {
		r.detachLocked(key, stale)
	}
	e := &entry{runID: runID, subs: make(map[*Subscription]struct{})}
	r.runs[key] = e
	return Handle{r: r, key: key, entry: e}
}

// degrade 是一次缓冲降级的记录：reason 是诱因（日志用），err 是序列化
// 错误（其余诱因为 nil）。
type degrade struct {
	reason string
	err    error
}

// Publish 把运行的一条事件追加进缓冲并唤醒订阅者：永不阻塞、不执行订阅
// 者工作。条目已结束或已脱离即空转。序列化失败或超出内存上限时该运行转
// 为不可重放——条目脱离中继、在挂订阅关闭、缓冲释放——运行本身不受影
// 响，调用方照常转发该事件。全局上限触顶时先丢弃已结束运行（保留窗内）
// 的条目腾出余量，仍放不下才降级当前运行。降级日志在中继锁外记录：日
// 志汇聚端阻塞不得冻结全部运行的发布与订阅。
func (h Handle) Publish(evt aguievents.Event) {
	if h.entry == nil {
		return
	}
	payload, err := eventPayload(evt)
	terminal := isTerminal(evt)
	r := h.r
	r.mu.Lock()
	dg := h.publishLocked(payload, terminal, err)
	r.mu.Unlock()
	if dg.reason != "" {
		r.warnDegraded(h.key, h.entry.runID, dg.reason, dg.err)
	}
}

// publishLocked 是 Publish 的临界区：按序判定序列化失败、单运行上限、全
// 局上限（先弃保留窗条目），都不触发才追加并唤醒。返回零值即正常追加或
// 空转。
func (h Handle) publishLocked(payload []byte, terminal bool, err error) degrade {
	e := h.entry
	r := h.r
	if e.detached || e.done {
		return degrade{}
	}
	switch {
	case err != nil:
		r.detachLocked(h.key, e)
		return degrade{reason: "marshal", err: err}
	case e.bytes+len(payload) > r.runCap:
		r.detachLocked(h.key, e)
		return degrade{reason: "run_buffer_cap"}
	case r.total+len(payload) > r.totalCap && !r.evictRetainedLocked(len(payload)):
		r.detachLocked(h.key, e)
		return degrade{reason: "total_cap"}
	default:
		e.frames = append(e.frames, Frame{Payload: payload, Terminal: terminal})
		e.bytes += len(payload)
		r.total += len(payload)
		r.wakeLocked(e)
		return degrade{}
	}
}

// evictRetainedLocked 丢弃已结束运行（保留窗内）的条目以腾出全局上限的
// 余量，返回此刻是否容得下 need 字节。保留窗条目只服务终态后的迟到重
// 连，属可弃部分：其占用计入全局上限，不清会让一波集中收尾把在途运行
// 挤成不可重放。
func (r *Relay) evictRetainedLocked(need int) bool {
	for key, e := range r.runs {
		if e.done {
			r.releaseRetainedLocked(key, e)
		}
	}
	return r.total+need <= r.totalCap
}

// releaseRetainedLocked 释放一个已结束运行的条目：没有在挂订阅即脱离；
// 仍有订阅在重放则只标记到期（不再接受新订阅），缓冲留到它们读完——
// 保留窗内的重连同样要整轮不重不漏，到期不能把重放拦腰截断。
func (r *Relay) releaseRetainedLocked(key runKey, e *entry) {
	if len(e.subs) == 0 {
		r.detachLocked(key, e)
		return
	}
	e.expired = true
}

// End 标记运行结束：此后不再追加，条目进入保留窗，到期后不再接受新订阅
// （在挂的订阅读完即释放）。先于保留窗到期的订阅可整轮重放并立即收口。
func (h Handle) End() {
	if h.entry == nil {
		return
	}
	r := h.r
	r.mu.Lock()
	defer r.mu.Unlock()
	e := h.entry
	if e.detached || e.done {
		return
	}
	e.done = true
	r.wakeLocked(e)
	e.expiry = r.afterFunc(r.retention, func() { r.expire(h.key, e) })
}

// expire 是保留窗到期回调：条目仍是该键的当前条目才释放（被替换或已脱
// 离的条目早已释放）。
func (r *Relay) expire(key runKey, e *entry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runs[key] != e {
		return
	}
	r.releaseRetainedLocked(key, e)
}

// Subscribe 订阅一个在途（或保留窗内已结束）的运行：userKey、threadID、
// runID 三者与条目全等才命中。未命中返回 false——条目不存在、已脱离
// （降级 / 被替换 / 中继已关闭）、保留窗已到或任一标识不符。命中的订阅
// 自序号 0 起重放已缓冲的帧，再按序号无缝续接实时帧。
func (r *Relay) Subscribe(userKey, threadID, runID string) (*Subscription, bool) {
	// 消费侧以接口持有中继，typed-nil（(*Relay)(nil)）会绕过调用方的判空；
	// 未命中即可，不让一次装配疏漏变成请求期 panic。
	if r == nil {
		return nil, false
	}
	key := runKey{userKey: userKey, threadID: threadID}
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.runs[key]
	if r.closed || e == nil || e.runID != runID || e.expired {
		return nil, false
	}
	sub := &Subscription{r: r, key: key, entry: e, notify: make(chan struct{}, 1)}
	e.subs[sub] = struct{}{}
	return sub, true
}

// Active 报告该会话当前是否有在途条目：条目存在且未结束、未到期、未脱离
// 即返回其 runId 与 true，只看键不看 runId（同键至多一个条目，同键新一轮
// 即其 runId）。供跟流在途检测补一路——track 事件查无在途时据此判断
// （RUN_STARTED 尚未落库的窗口里，运行已在途、可被立即跟流），返回的
// runId 即跟流目标。
func (r *Relay) Active(userKey, threadID string) (string, bool) {
	// 与 Subscribe 同一口径：消费侧以接口持有中继，typed-nil 不得变成请
	// 求期 panic。
	if r == nil {
		return "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.runs[runKey{userKey: userKey, threadID: threadID}]
	if e == nil || e.done || e.expired || e.detached {
		return "", false
	}
	return e.runID, true
}

// Close 关闭中继：全部条目脱离、缓冲释放、在挂订阅关闭；此后 Begin 返回
// 空转句柄、Subscribe 一律未命中。可重复调用。
func (r *Relay) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.closed = true
	for key, e := range r.runs {
		r.detachLocked(key, e)
	}
}

// detachLocked 让条目脱离中继：从表中移除、释放缓冲占用、停止保留窗定
// 时器、关闭其全部订阅。可重复调用（缓冲置空后各步均为空操作）。
func (r *Relay) detachLocked(key runKey, e *entry) {
	if r.runs[key] == e {
		delete(r.runs, key)
	}
	e.detached = true
	e.frames = nil
	r.total -= e.bytes
	e.bytes = 0
	if e.expiry != nil {
		e.expiry.Stop()
		e.expiry = nil
	}
	for sub := range e.subs {
		sub.closed = true
		signalLocked(sub)
	}
	e.subs = nil
}

// wakeLocked 唤醒条目的全部订阅者（非阻塞，容量 1 的信号合并）。
func (r *Relay) wakeLocked(e *entry) {
	for sub := range e.subs {
		signalLocked(sub)
	}
}

func signalLocked(sub *Subscription) {
	select {
	case sub.notify <- struct{}{}:
	default:
	}
}

// warnDegraded 记录缓冲降级：跟流此后回落查库，是排查「恢复输出仍在轮
// 询」的唯一线索。
func (r *Relay) warnDegraded(key runKey, runID, reason string, err error) {
	if r.logger == nil {
		return
	}
	attrs := []any{"thread_id", key.threadID, "run_id", runID, "reason", reason}
	if err != nil {
		attrs = append(attrs, "error", err)
	}
	r.logger.Warn("agent relay: run buffer detached, follow falls back to track polling", attrs...)
}

// isTerminal 判定事件是否为运行终态（与框架 terminalRunSignal 同口径）。
func isTerminal(evt aguievents.Event) bool {
	switch evt.(type) {
	case *aguievents.RunFinishedEvent, *aguievents.RunErrorEvent:
		return true
	default:
		return false
	}
}

// eventPayload 序列化事件，病态事件实现（含 nil 事件）的 panic 一律收敛为
// 错误：按序列化失败降级，中继的任何异常都不得抛回运行的转发 goroutine。
func eventPayload(evt aguievents.Event) (payload []byte, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			payload, err = nil, fmt.Errorf("relay: event serialization panicked: %v", rec)
		}
	}()
	return evt.ToJSON()
}

// Subscription 是一个订阅者的读取面：共享条目的只增缓冲，持有自己的游
// 标。读取循环跑在调用方 goroutine（跟流的 HTTP handler），中继不为订
// 阅者起 goroutine。
type Subscription struct {
	r      *Relay
	key    runKey
	entry  *entry
	next   int
	notify chan struct{}
	closed bool
}

// Pending 取走游标之后已缓冲的帧并推进游标，同时清掉唤醒信号；返回的
// 切片引用中继的共享缓冲，只读（容量截断到长度：订阅者即便误 append
// 也写不进后续帧的槽位）。ok=false 表示订阅已终结且无帧可读：运行已
// 结束且缓冲读尽，或被中继关闭（条目脱离、订阅方自行 Close）。
func (s *Subscription) Pending() ([]Frame, bool) {
	r := s.r
	r.mu.Lock()
	defer r.mu.Unlock()
	select {
	case <-s.notify:
	default:
	}
	if s.closed {
		return nil, false
	}
	e := s.entry
	if s.next >= len(e.frames) {
		return nil, !e.done
	}
	frames := e.frames[s.next:len(e.frames):len(e.frames)]
	s.next = len(e.frames)
	return frames, true
}

// Notify 是唤醒信号：有新帧、运行结束或订阅被中继关闭时发出。容量 1，
// 多次发布合并为一次信号；调用方在 Pending 返回空帧后等待它。
func (s *Subscription) Notify() <-chan struct{} {
	return s.notify
}

// Close 退订：此后 Pending 一律报告终结，不再收到唤醒；是到期条目的最后
// 一个订阅时顺带释放该条目。可重复调用。
func (s *Subscription) Close() {
	r := s.r
	r.mu.Lock()
	defer r.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	e := s.entry
	delete(e.subs, s)
	if e.expired && len(e.subs) == 0 {
		r.detachLocked(s.key, e)
	}
}
