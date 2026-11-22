package task

import (
	"context"
	"fmt"
	"log/slog"

	"grape/internal/biz"
)

// KnowledgeIndexTask 是知识条目索引事件消费任务的宿主：构造期向事件设施
// （biz.EventBus，go_event 封装层实现）注册消费 handler——事件设施订阅注册
// 全生命周期可用（启动后动态注册即时生效），grape 统一取装配期注册：早于
// 任何启动、注册失败即拒绝装配，不依赖 Kratos servers 并发启动顺序。实现
// Kratos 的 transport.Server 接口随应用启停；启停为空操作——事件设施消费
// 循环由 InstanceStartedTask 独占（多消费任务的分工：订阅各管各的，启停
// 归启动事件宿主）。
type KnowledgeIndexTask struct {
	logger *slog.Logger
}

// NewKnowledgeIndexTask 构造知识条目索引消费任务并注册消费者。
func NewKnowledgeIndexTask(bus biz.EventBus, handler biz.DocumentIndexHandler, logger *slog.Logger) (*KnowledgeIndexTask, error) {
	if err := bus.SubscribeDocumentIndex(handler); err != nil {
		return nil, fmt.Errorf("task: subscribe knowledge document index: %w", err)
	}
	return &KnowledgeIndexTask{logger: logger}, nil
}

// Start 记录消费面就绪日志（订阅已在构造期注册，消费循环由
// InstanceStartedTask 启动）。
func (t *KnowledgeIndexTask) Start(ctx context.Context) error {
	t.logger.InfoContext(ctx, "knowledge document index consumer active",
		slog.String("event", "kb_document.index_requested"))
	return nil
}

// Stop 空操作：消费循环启停归 InstanceStartedTask（见类型注释）。
func (t *KnowledgeIndexTask) Stop(context.Context) error { return nil }
