package biz

import (
	"context"
	"time"
)

// 领域事件契约：biz 只声明消息形态与消费/宿主接口，具体事件组件（投递、
// 认领、重试）由框架适配层（internal/data/eventbus，go_event 封装）实现，
// 业务层不感知事件组件类型。事件为 outbox 形态——发布在业务事务内登记，
// 与业务写原子同生；消费侧为认领消费（at-least-once），handler 幂等是
// 消费方责任。

// DocumentIndexRequest 是知识条目索引请求的领域消息：条目创建/正文更新/
// 重建索引/上传摄取时在业务事务内登记（kb_document.index_event_id 记录
// 事件主键、index_requested_at 记录请求时刻），消费侧按载荷重建操作者
// 身份执行摄取管线。
type DocumentIndexRequest struct {
	// TenantID / UserID 是请求现场的操作者身份：事件表无租户列，租户事实
	// 随载荷走；消费侧以它重建租户事务（app.tenant_id）与审计列操作者。
	TenantID string
	UserID   int64
	// DocumentID 是目标条目。
	DocumentID int64
	// EventID 是事件主键（go_event 事件 ID）：kb_document.index_event_id
	// 的 CAS 依据——消费登记、成功/失败回写均按它条件更新，防迟到事件
	// 覆盖已被更新事件占位的行。
	EventID string
	// RequestedAt 是发布时刻（事件 occurred_at）：目录行 index_requested_at
	// 的同源值，消费登记时按「请求时间不早于行内值」判定事件新旧。
	RequestedAt time.Time
}

// DocumentIndexHandler 是知识条目索引请求的消费者：事件设施认领到事件后
// 调用。返回非 nil 即本次处理失败（事件设施按订阅重试策略重投，达上限
// 置事件终态失败——目录行由介质维护扫尾复位）；实现须以 EventID 为幂等键。
type DocumentIndexHandler interface {
	HandleDocumentIndex(ctx context.Context, req DocumentIndexRequest) error
}

// EventBus 是事件消费宿主契约（由事件设施实现）：进程级消费订阅与生命周期
// 面，事件面跨域生长、不绑定单一领域，故命名不带域前缀。生命周期随应用
// 启停（transport.Server 形态注册），订阅必须在启动前完成。
type EventBus interface {
	// SubscribeDocumentIndex 注册索引请求消费者；必须在 Start 之前调用
	//（事件设施启动后注册会被拒绝）。
	SubscribeDocumentIndex(h DocumentIndexHandler) error
	// Start 启动消费循环（后台运行，不阻塞）。
	Start(ctx context.Context) error
	// Stop 优雅停机：等待在途处理完成或 ctx 到期。
	Stop(ctx context.Context) error
}
