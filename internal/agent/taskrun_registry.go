// taskrun_registry.go 是父运行登记与卡片 hook：回送器（deliverer）据此判
// 定「父会话是否有在途运行」——在途只推任务结果卡片（不落锚点消费），空
// 闲才注入唤醒运行；卡片经 hook 的 Emit 进父运行的事件流（SSE + track）。
//
// 两个 hook 经 stack.go 的 withRunnerOptions 只挂主 AG-UI runner（快照器
// 不挂）。同会话并发运行被框架禁止（ErrRunAlreadyExists），一键一值；
// trackHook 的注销可能与下一轮运行的登记竞争（框架 unregister 先于 hook
// goroutine 的调度），remove 必须按 run 句柄比对、只清自己的登记。
//
// 本包测不到真实 Run 句柄（框架 Run 不可在包外构造出带输入的实例），解析
// 与事件构造拆成包级纯函数直测；hook 的真实生命周期由使用真实框架 runner
// 的测试覆盖（taskrun_registry_e2e_test.go）。

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"grape/internal/agent/identity"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	aguirunner "trpc.group/trpc-go/trpc-agent-go/server/agui/runner"
)

// ErrRunNotInFlight 表示目标父会话没有可投递的在途运行：未登记，或登记的
// 运行刚结束（Emit 运行已结束错误视同不在途）。卡片投递是 best-effort，
// 调用方据此回落补投路径。
var ErrRunNotInFlight = errors.New("agent: taskrun parent run not in flight")

// aguiRunClosedText 是框架 aguirunner 包未导出的 errRunClosed 文案
// （run_hook.go：errors.New("agui: run closed")，Emit 原样返回）。框架未
// 导出错误值，只能按文本比对；文案变化时本判定退化为普通错误（仅多一条
// Warn 日志），不影响正确性。
const aguiRunClosedText = "agui: run closed"

// isAGUIRunClosed 判定 Emit 的错误是否为「运行已结束」。
func isAGUIRunClosed(err error) bool {
	return err != nil && err.Error() == aguiRunClosedText
}

// runKey 是登记键：userKey + threadID（与中继、运行门控同口径，不跨租户
// 不跨会话）。
type runKey struct {
	userKey  string
	threadID string
}

// runRegistry 是父运行在途登记表：trackHook 登记每次主 runner 的运行直至
// 收尾，emit / get 供回送器投卡片与判在途。
type runRegistry struct {
	mu     sync.Mutex
	runs   map[runKey]*aguirunner.Run
	logger *slog.Logger
}

// newRunRegistry 构造登记表；logger 为 nil 时回落 slog.Default()。
func newRunRegistry(logger *slog.Logger) *runRegistry {
	if logger == nil {
		logger = slog.Default()
	}
	return &runRegistry{runs: make(map[runKey]*aguirunner.Run), logger: logger}
}

// trackHook 返回运行登记 hook：登记本次运行后立即返回，注销等待在独立
// goroutine 里挂到运行 ctx 取消。两个事实决定这个形状：
//  1. 框架 runEventLoop 在返回前等待全部 hook 返回（hookRemaining == 0
//     才收口），hook 若阻塞到 ctx.Done 会与它互相等待——ctx 取消只发生
//     在循环返回之后，正常完成的运行将死锁；
//  2. 运行 ctx 在每条退出路径（正常收尾、终态提前返回、外层取消、hook
//     出错）都会被 cancel，注销因此必然发生，登记寿命与运行严格同界。
//
// 身份缺失不登记（回送面的在途判定自然落空，唤醒走补投路径）；hook 恒
// 返回 nil——返回错误会被框架按 RUN_ERROR 终止本次运行。
func (r *runRegistry) trackHook() aguirunner.RunHook {
	return func(ctx context.Context, run *aguirunner.Run) error {
		if run == nil || run.Input() == nil || run.Input().ThreadID == "" {
			return nil
		}
		userKey, err := identity.UserKeyFromContext(ctx)
		if err != nil {
			return nil
		}
		threadID := run.Input().ThreadID
		r.put(userKey, threadID, run)
		go func() {
			<-ctx.Done()
			r.remove(userKey, threadID, run)
		}()
		return nil
	}
}

// cardHook 返回卡片 hook：读运行输入 forwardedProps 里 taskRunForwardedProp
// 键的任务卡片载荷（回送器构造唤醒/注入输入时放进父运行的输入），逐条
// Emit 成 task_run_result Custom 事件。无载荷静默跳过；解析失败与 Emit 失
// 败只记 Warn——卡片投递是旁路，hook 返回错误会被框架按 RUN_ERROR 终止运
// 行，绝不反噬。
func (r *runRegistry) cardHook() aguirunner.RunHook {
	return func(ctx context.Context, run *aguirunner.Run) error {
		if run == nil || run.Input() == nil {
			return nil
		}
		cards, err := taskRunCardsFromInput(run.Input())
		if err != nil {
			r.logger.WarnContext(ctx, "agent: parse taskrun card payload failed",
				"threadId", run.Input().ThreadID, "error", err)
			return nil
		}
		for _, card := range cards {
			if err := run.Emit(ctx, taskRunCardEvent(card)); err != nil {
				r.logger.WarnContext(ctx, "agent: emit task run card failed",
					"taskId", card.TaskID, "threadId", run.Input().ThreadID, "error", err)
			}
		}
		return nil
	}
}

// get 返回登记中的父运行句柄；未登记返回 false。
func (r *runRegistry) get(userKey, threadID string) (*aguirunner.Run, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run, ok := r.runs[runKey{userKey, threadID}]
	return run, ok
}

// emit 向登记中的父运行事件流投递事件：未登记与运行刚结束都返回
// ErrRunNotInFlight（视同不在途），其余 Emit 错误原样返回。
func (r *runRegistry) emit(ctx context.Context, userKey, threadID string, evt aguievents.Event) error {
	run, ok := r.get(userKey, threadID)
	if !ok {
		return fmt.Errorf("%w: %s %s", ErrRunNotInFlight, userKey, threadID)
	}
	if err := run.Emit(ctx, evt); err != nil {
		if isAGUIRunClosed(err) {
			return fmt.Errorf("%w: %s %s", ErrRunNotInFlight, userKey, threadID)
		}
		return err
	}
	return nil
}

// put 登记一次运行（同键已有登记时覆盖——框架禁止同会话并发运行，残留只
// 可能是上一轮尚未注销的陈项）。
func (r *runRegistry) put(userKey, threadID string, run *aguirunner.Run) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs[runKey{userKey, threadID}] = run
}

// remove 注销一次运行：同键可能已被下一轮运行重新登记（框架 unregister
// 先于 hook goroutine 的注销调度），只清仍指向自己（同一句柄）的登记。
func (r *runRegistry) remove(userKey, threadID string, run *aguirunner.Run) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := runKey{userKey, threadID}
	if cur, ok := r.runs[key]; ok && cur == run {
		delete(r.runs, key)
	}
}

// taskRunCardsFromInput 解析运行输入 forwardedProps 的卡片载荷。
func taskRunCardsFromInput(input *adapter.RunAgentInput) ([]TaskRunCard, error) {
	if input == nil {
		return nil, nil
	}
	props, ok := input.ForwardedProps.(map[string]any)
	if !ok {
		return nil, nil
	}
	return taskRunCardsFromProps(props[taskRunForwardedProp])
}

// taskRunCardsFromProps 解析 forwardedProps.taskrun 的卡片载荷。约定形态
// 是 JSON 数组（每元素一张 TaskRunCard），兼容三种到达形态：回送器直接放
// 入的已解码 []TaskRunCard；JSON 文本（string / json.RawMessage）；经框
// 架 JSON 解码的 []any of map[string]any——统一经 marshal→unmarshal 归
// 一。nil（键缺失或载荷为 nil）视为无载荷返回空；空数组同样无事可做。
func taskRunCardsFromProps(raw any) ([]TaskRunCard, error) {
	switch v := raw.(type) {
	case nil:
		return nil, nil
	case []TaskRunCard:
		return v, nil
	case json.RawMessage:
		return decodeTaskRunCards(v)
	case string:
		return decodeTaskRunCards([]byte(v))
	default:
		data, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("agent: encode taskrun card payload: %w", err)
		}
		return decodeTaskRunCards(data)
	}
}

// decodeTaskRunCards 把 JSON 数组文本解码为卡片集合。
func decodeTaskRunCards(data []byte) ([]TaskRunCard, error) {
	var cards []TaskRunCard
	if err := json.Unmarshal(data, &cards); err != nil {
		return nil, fmt.Errorf("agent: decode taskrun card payload: %w", err)
	}
	return cards, nil
}

// taskRunCardEvent 构造任务结果卡片事件（Custom 事件，Value 为卡片结构，
// 经 json tag 出协议）。
func taskRunCardEvent(card TaskRunCard) aguievents.Event {
	return aguievents.NewCustomEvent(taskRunEventName, aguievents.WithValue(card))
}
