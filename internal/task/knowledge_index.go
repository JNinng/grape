package task

import (
	"context"
	"fmt"
	"log/slog"

	"grape/internal/biz"
)

// KnowledgeIndexTask 是知识条目索引事件消费任务的宿主：订阅（注入消费
// handler）与启停都转发给事件设施（biz.KnowledgeEventBus，go_event 封装
// 层实现）。实现 Kratos 的 transport.Server 接口，以普通 server 的身份
// 注册进 kratos.Server(...)：Start/Stop 即消费循环生命周期，随应用启停。
// 订阅必须在 Start 内先行完成（事件设施的 Runner 启动后注册会被拒绝）。
type KnowledgeIndexTask struct {
	bus     biz.KnowledgeEventBus
	handler biz.DocumentIndexHandler
	logger  *slog.Logger
}

// NewKnowledgeIndexTask 构造知识条目索引消费任务。
func NewKnowledgeIndexTask(bus biz.KnowledgeEventBus, handler biz.DocumentIndexHandler, logger *slog.Logger) *KnowledgeIndexTask {
	return &KnowledgeIndexTask{bus: bus, handler: handler, logger: logger}
}

// Start 订阅索引请求消费者并启动消费循环。订阅在启动前完成是事件设施的
// 生命周期约束；消费在后台运行，Start 立即返回。
func (t *KnowledgeIndexTask) Start(ctx context.Context) error {
	if err := t.bus.SubscribeDocumentIndex(t.handler); err != nil {
		return fmt.Errorf("task: subscribe knowledge document index: %w", err)
	}
	t.logger.InfoContext(ctx, "knowledge document index consumer subscribed",
		slog.String("event", "kb_document.index_requested"))
	return t.bus.Start(ctx)
}

// Stop 优雅停机：等待在途事件处理完成（超时放行，未完成租约待接管）。
func (t *KnowledgeIndexTask) Stop(ctx context.Context) error {
	return t.bus.Stop(ctx)
}
