// relay_runner.go 是主 AG-UI runner 的事件流中继装饰器（tee）：把每次运行
// 的事件流复制一份进进程内中继（relay 包），供刷新/断连后的跟流请求整轮
// 重放并实时续接。
//
// 挂点是 Run 的事件通道而非翻译回调（WithTranslateCallbacks）：真实运行的
// RUN_STARTED、ack 续跑（tool 角色输入）的 TOOL_CALL_RESULT 都在
// RunFromContext 注入之前发出，RunHook 经 Emit 发出的确认事件（ack 的
// tool_confirmation）绕过 after-translate——只有通道上的事件才是原 SSE 序
// 列的全集，且与落库序列同序（recordTrackEvent 先于通道发送）。
//
// 转发语义：逐条原对象直送（out <- evt），背压与无装饰器时一致——外侧消
// 费方停读即运行的事件发出侧停步。tee goroutine 无论外侧是否还有人读，
// 都把内侧通道排空到关闭后再关外侧：框架 emit 在通道发送上阻塞，提前弃
// 读会让运行永久卡死。中继的任何失败（序列化失败、超限）只让该运行不可
// 重放，不改变转发、不阻塞、不 panic 运行。
package agent

import (
	"context"
	"errors"

	"grape/internal/agent/identity"
	"grape/internal/agent/relay"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	aguirunner "trpc.group/trpc-go/trpc-agent-go/server/agui/runner"
)

// relayRunner 装饰主 runner：Run 的事件流经中继缓冲后原样转发；
// Cancel 与 MessagesSnapshot 原样委托——框架 SSE 服务对 runner 做可选能
// 力的类型断言（/agui/cancel、/agui/history），装饰器不转发即 501。
type relayRunner struct {
	inner       aguirunner.Runner
	relay       *relay.Relay
	canceler    aguirunner.Canceler
	snapshotter aguirunner.MessagesSnapshotter
	// onEnd 是运行收尾回调：流循环结束（内侧通道已关闭，框架已注销运行）
	// 且中继条目 End 之后异步触发，参数为运行的归属键与 runId（子 agent
	// 结果补投的挂点）；未设置即不触发。
	onEnd func(userKey, threadID, runID string)
}

var _ interface {
	aguirunner.Runner
	aguirunner.Canceler
	aguirunner.MessagesSnapshotter
} = (*relayRunner)(nil)

// relayRunnerOption 是 newRelayRunner 的可选装配项。
type relayRunnerOption func(*relayRunner)

// withRelayRunnerOnEnd 注册运行收尾回调（见 relayRunner.onEnd）。
func withRelayRunnerOnEnd(fn func(userKey, threadID, runID string)) relayRunnerOption {
	return func(d *relayRunner) { d.onEnd = fn }
}

// newRelayRunner 用中继装饰主 runner。内层必须具备 Cancel 与
// MessagesSnapshot 能力（装配层无条件开启 cancel 与快照，缺失属装配错
// 误，在启动期暴露而非请求期 501）。可选项缺省不注册收尾回调。
func newRelayRunner(inner aguirunner.Runner, r *relay.Relay, opts ...relayRunnerOption) (aguirunner.Runner, error) {
	if inner == nil {
		return nil, errors.New("agent: relay runner requires an inner runner")
	}
	if r == nil {
		return nil, errors.New("agent: relay runner requires a relay")
	}
	canceler, ok := inner.(aguirunner.Canceler)
	if !ok {
		return nil, errors.New("agent: relay runner requires inner aguirunner.Canceler")
	}
	snapshotter, ok := inner.(aguirunner.MessagesSnapshotter)
	if !ok {
		return nil, errors.New("agent: relay runner requires inner aguirunner.MessagesSnapshotter")
	}
	d := &relayRunner{inner: inner, relay: r, canceler: canceler, snapshotter: snapshotter}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	return d, nil
}

// Run 启动一次运行：内层错误原样返回（ErrRunAlreadyExists 等，调用方按
// errors.Is 判别）；成功后按认证身份登记中继并返回转发通道。身份缺失或
// 内层交出空通道时不中继——原样交回内层结果，中继绝不成为运行失败的新
// 原因。
func (d *relayRunner) Run(ctx context.Context, input *adapter.RunAgentInput) (<-chan aguievents.Event, error) {
	inner, err := d.inner.Run(ctx, input)
	if err != nil || inner == nil || input == nil {
		return inner, err
	}
	userKey, err := identity.UserKeyFromContext(ctx)
	if err != nil {
		return inner, nil
	}
	out := make(chan aguievents.Event)
	go d.relayStream(userKey, input, inner, out)
	return out, nil
}

// relayStream 是 tee 的转发循环：每条事件先进缓冲再转发（缓冲永不落后于
// 原始消费方已收到的事件）；内侧排空到关闭后结束中继条目，再异步触发收尾
// 回调（不得阻塞收尾），最后关闭外侧。
func (d *relayRunner) relayStream(userKey string, input *adapter.RunAgentInput, in <-chan aguievents.Event, out chan<- aguievents.Event) {
	defer close(out)
	h := d.relay.Begin(userKey, input.ThreadID, input.RunID)
	for evt := range in {
		h.Publish(evt)
		out <- evt
	}
	// 内侧通道已关闭（框架已注销本次运行）：先收口中继条目再触发收尾回
	// 调，回调看到的是已 End 的保留窗条目。
	h.End()
	if d.onEnd != nil {
		go d.onEnd(userKey, input.ThreadID, input.RunID)
	}
}

func (d *relayRunner) Cancel(ctx context.Context, input *adapter.RunAgentInput) error {
	return d.canceler.Cancel(ctx, input)
}

func (d *relayRunner) MessagesSnapshot(ctx context.Context, input *adapter.RunAgentInput) (<-chan aguievents.Event, error) {
	return d.snapshotter.MessagesSnapshot(ctx, input)
}
