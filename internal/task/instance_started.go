package task

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"grape/internal/biz"
)

// InstanceID 是进程实例 ID 的装配命名类型（IP-PID 形态，pkg/utils.InstanceId
// 同源值，进程生命周期内恒定）：与 AppID 同为 string 底型，wire 装配以命名
// 类型消歧同型参数。
type InstanceID string

// AppID 是 Kratos 应用 ID 的装配命名类型（服务注册身份，现取主机名，跨
// 重启稳定）：与 InstanceID 同为 string 底型，wire 装配以命名类型消歧。
type AppID string

// InstanceStartedTask 是进程启动事件的宿主：构造期注册广播与认领两路订阅
// （wire 装配期即完成，早于任何 Start）；Start 内先启动事件消费循环、再发
// 布本进程启动事件——发布必须严格晚于消费循环就绪（广播基线锚定 Start
// 时刻，而 Kratos servers 并发启动、顺序不可依赖），故事件设施的启停与
// 启动发布归本任务独占。实现 transport.Server 接口随应用启停。
type InstanceStartedTask struct {
	bus        biz.EventBus
	instanceID InstanceID
	appID      AppID
	startedAt  time.Time
	logger     *slog.Logger
}

// NewInstanceStartedTask 构造启动事件任务并注册广播/认领两路订阅。
// instanceID 是进程实例 ID，appID 是 Kratos 应用 ID，startedAt 是进程
// 启动时刻。
func NewInstanceStartedTask(bus biz.EventBus, instanceID InstanceID, appID AppID, startedAt time.Time, logger *slog.Logger) (*InstanceStartedTask, error) {
	t := &InstanceStartedTask{
		bus:        bus,
		instanceID: instanceID,
		appID:      appID,
		startedAt:  startedAt,
		logger:     logger,
	}
	if err := bus.SubscribeInstanceStartedBroadcast(t.record("broadcast")); err != nil {
		return nil, fmt.Errorf("task: subscribe instance started broadcast: %w", err)
	}
	if err := bus.SubscribeInstanceStartedClaim(t.record("claim")); err != nil {
		return nil, fmt.Errorf("task: subscribe instance started claim: %w", err)
	}
	return t, nil
}

// Start 启动事件消费循环并发布本进程启动事件。启动事件是通知类消息：
// 发布失败记日志不阻断应用启动（对端感知缺失可容忍，进程启动本身不受
// 影响）。
func (t *InstanceStartedTask) Start(ctx context.Context) error {
	if err := t.bus.Start(ctx); err != nil {
		return fmt.Errorf("task: start event bus: %w", err)
	}
	if err := t.bus.PublishInstanceStarted(ctx, string(t.instanceID), string(t.appID), t.startedAt); err != nil {
		t.logger.WarnContext(ctx, "publish instance started event failed",
			slog.String("instance_id", string(t.instanceID)), slog.Any("error", err))
	}
	t.logger.InfoContext(ctx, "instance started event published",
		slog.String("event", "runtime.instance_started"),
		slog.String("instance_id", string(t.instanceID)), slog.String("app_id", string(t.appID)))
	return nil
}

// Stop 优雅停机：事件消费循环归本任务（见类型注释），等待在途事件处理
// 完成（超时放行，未完成租约待接管）。
func (t *InstanceStartedTask) Stop(ctx context.Context) error {
	return t.bus.Stop(ctx)
}

// instanceStartedHandlerFunc 是 biz.InstanceStartedHandler 的函数适配。
type instanceStartedHandlerFunc func(ctx context.Context, started biz.InstanceStarted) error

// HandleInstanceStarted 调用适配的函数。
func (f instanceStartedHandlerFunc) HandleInstanceStarted(ctx context.Context, started biz.InstanceStarted) error {
	return f(ctx, started)
}

// record 返回按消费模式标记日志的启动事件消费者。
func (t *InstanceStartedTask) record(mode string) biz.InstanceStartedHandler {
	return instanceStartedHandlerFunc(func(ctx context.Context, started biz.InstanceStarted) error {
		t.logger.InfoContext(ctx, "instance started event delivered",
			slog.String("mode", mode),
			slog.String("event_id", started.EventID),
			slog.String("instance_id", started.InstanceID),
			slog.String("app_id", started.AppID),
			slog.Time("started_at", started.StartedAt))
		return nil
	})
}
