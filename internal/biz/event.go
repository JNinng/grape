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

// InstanceStarted 是进程启动事件的领域消息：本进程消费循环就绪后发布，
// 广播（每在跑实例即时感知）与认领（跨实例恰好一次）两种消费模式各挂一
// 订阅。直接发布（非 outbox，不经业务事务）——启动通知可容忍丢失，失败
// 不阻断应用启动。
type InstanceStarted struct {
	// EventID / OccurredAt 是信封折叠事实：事件主键与发生时刻（发布侧由
	// 事件库生成）。启动通知无业务幂等键用途，仅随消息透出。
	EventID    string
	OccurredAt time.Time
	// InstanceID 是进程实例 ID（IP-PID 形态，与 pkg/utils.InstanceId 同源
	// 值）：区分同主机多次重启与多进程，进程生命周期内恒定。
	InstanceID string
	// AppID 是 Kratos 应用 ID（服务注册身份，现取主机名）：标识部署节点，
	// 跨重启稳定。
	AppID string
	// StartedAt 是进程启动时刻（main 包初始化捕获），与发布时刻
	// OccurredAt 区分——消费侧可据此计算实例在线时长。
	StartedAt time.Time
}

// InstanceStartedHandler 是进程启动事件的消费者：广播订阅失败记日志跳过、
// 认领订阅按重试策略重投；启动通知无业务副作用，实现无需幂等。
type InstanceStartedHandler interface {
	HandleInstanceStarted(ctx context.Context, started InstanceStarted) error
}

// EventBus 是事件消费宿主契约（由事件设施实现）：进程级消费订阅与生命周期
// 面，事件面跨域生长、不绑定单一领域，故命名不带域前缀。生命周期随应用
// 启停（transport.Server 形态注册），订阅注册在启停全生命周期可用——消费
// 循环启动前注册随 Start 统一装配，启动后注册即时生效，Stop 后拒绝。发布
// 分两形态：
// 直接发布（Publish*，发布即提交，适合可容忍丢失的通知类消息）与 outbox
// 追加（业务事务内登记，见 pg_sqlc.IndexEventAppender——入参是调用方事务，
// biz 不感知）。
type EventBus interface {
	// SubscribeDocumentIndex 注册索引请求消费者。
	SubscribeDocumentIndex(h DocumentIndexHandler) error
	// PublishInstanceStarted 直接发布进程启动事件：发布语句独立提交，不经
	// 业务事务。必须在消费循环就绪后发布（广播基线锚定 Start 时刻，宿主
	// 任务在 Start 内紧随消费循环启动发布）。
	PublishInstanceStarted(ctx context.Context, instanceID, appID string, startedAt time.Time) error
	// SubscribeInstanceStartedBroadcast 广播订阅进程启动事件：发完即忘——
	// 每实例投递、失败记日志跳过、不重试，起点锚定订阅生效时刻（启动前
	// 注册锚定消费循环 Start，启动后注册锚定注册时刻），生效前与停机期间
	// 发布的不补投。
	SubscribeInstanceStartedBroadcast(h InstanceStartedHandler) error
	// SubscribeInstanceStartedClaim 认领订阅进程启动事件：at-least-once——
	// 独立消费者身份认领、失败按重试策略重投，停机期间发布的不漏。
	SubscribeInstanceStartedClaim(h InstanceStartedHandler) error
	// Start 启动消费循环（后台运行，不阻塞）。
	Start(ctx context.Context) error
	// Stop 优雅停机：等待在途处理完成或 ctx 到期。
	Stop(ctx context.Context) error
}
