// Package eventbus 是 go_event（github.com/jninng/go_event）的框架适配层：
// 事件库的 Driver / RawEnvelope / Codec / Wake 装配仪式收进单一 Bus，向上
// 只暴露两张窄面——biz.EventBus（发布、消费订阅与生命周期）与 pg_sqlc
// 声明的 IndexEventAppender（业务事务内 outbox 追加）。业务层只见 biz
// 契约与强类型消息，不感知事件组件类型。
//
// 事件形态：领域低频事件走 outbox 发布（业务事务内 AppendTx，事件与业务
// 写原子同生）+ 认领消费（at-least-once：租约 30s、心跳 lease/3 续租、
// 重试上限 5、指数退避；超 MaxProcessing 停止续租，租约到期由其他实例
// 接管）。发布带合并投递键（同键最新一次发布取代待消费前驱），同一实体
// 的短期多次发布只消费最新一次。进程级通知事件（启动广播）走直接发布 +
// 广播/认领双订阅，不设合并键。建表归部署清单（sqlc/99_goevent.sql），
// 启动期只读自检（Verify）——结构缺失或漂移即拒绝启动。
package eventbus

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	go_event "github.com/jninng/go_event"
	"github.com/jninng/go_event/pgxc"

	"grape/internal/biz"
	"grape/internal/conf"
)

// 事件设施缺省参数：认领消费的租约与重试沿用 go_event 缺省口径，仅
// MaxProcessing 按大条目摄取预算显式调大（逐块嵌入的总时长可能超过库
// 缺省 10min；超限后心跳停止、租约被接管，at-least-once 下表现为重复
// 摄取，handler 超时与之对齐把该窗口压到最小）。wire 装配经 data 层的
// NewEventBus 适配（连接池取自 pg_sqlc.Data），本包不自带 ProviderSet。
const (
	// documentIndexMaxProcessing 是单个事件的最长处理时长（订阅级）。
	documentIndexMaxProcessing = 30 * time.Minute
	// documentIndexProcessTimeout 是 handler ctx 的超时，略小于
	// MaxProcessing：handler 先于心跳停止放弃，避免「心跳停了 handler
	// 还在跑」的接管重复窗口。
	documentIndexProcessTimeout = 29 * time.Minute
	// busStopGrace 是 Stop 的兜底等待时长：优雅停机等在途处理，超时放行。
	busStopGrace = 10 * time.Second
)

// Bus 是事件设施宿主：持有 go_event 的 Store / Wake / Publisher / Runner
// 装配，实现 biz.EventBus（发布/订阅/启停）与 pg_sqlc.IndexEventAppender
// （outbox 追加）两张窄面。订阅注册全生命周期可用（Stop 前）：Start 前注册
// 随 Start 统一装配，启动后注册即时生效（广播基线在注册调用内锚定）；grape
// 取装配期注册——全部消费方在 wire 装配期挂接，注册失败拒绝装配。
type Bus struct {
	store     *pgxc.Store
	wake      *go_event.LocalWake
	waker     *pgxc.Wake
	publisher *go_event.Publisher
	runner    *go_event.Runner
}

// NewBus 构造事件设施。schema 取 conf（留空用事件库缺省 public；grape
// 部署默认 grape_event，见 99_goevent.sql）；建表归部署清单，启动期为
// 只读自检（MigrateVerify）。cleanup 关闭跨实例唤醒监听的专用连接。
func NewBus(pool *pgxpool.Pool, conf *conf.Event, logger *slog.Logger) (*Bus, func(), error) {
	opts := []pgxc.Option{
		pgxc.WithMigrateMode(go_event.MigrateVerify),
		pgxc.WithLogger(logger),
	}
	if conf != nil && conf.GetSchema() != "" {
		opts = append(opts, pgxc.WithSchema(conf.GetSchema()))
	}
	store := pgxc.NewStore(pool, opts...)
	// 就近唤醒：同进程发布经 LocalWake 信号唤醒本实例 Runner，跨实例经
	// LISTEN/NOTIFY（专用长持连接，cleanup 释放）。
	wake := go_event.NewLocalWake()
	waker := pgxc.NewWake(pool, opts...)
	waker.Bind(wake)
	// 直接发布面（biz.EventBus.Publish*）：与 Runner 共享 Driver（schema
	// 与缺省 JSON Codec 同源）与就近唤醒——发布提交即唤醒本实例消费。
	publisher := go_event.NewPublisher(store.Driver, go_event.WithLocalWake(wake))
	runner := go_event.NewRunner(store.Driver,
		go_event.WithIdentity(documentIndexConsumer),
		go_event.WithLocalWake(wake),
		go_event.WithLogger(logger),
	)
	bus := &Bus{store: store, wake: wake, waker: waker, publisher: publisher, runner: runner}
	return bus, waker.Close, nil
}

// SubscribeDocumentIndex 注册知识条目索引请求消费者（biz.EventBus
// 契约）：认领消费，处理时长上限与 handler 超时见常量注释。
func (b *Bus) SubscribeDocumentIndex(h biz.DocumentIndexHandler) error {
	return go_event.Declare[documentIndexPayload](documentIndexEventName).
		SubscribeClaim(b.runner, b.handleDocumentIndex(h),
			go_event.WithMaxProcessing(documentIndexMaxProcessing))
}

// —— 进程启动事件——
// 直接发布 + 双消费模式：Publish 走库的强类型糖（事件 ID/编码/就近唤醒由
// 库承办，与 outbox 追加的「显式编码 + 手工 ID + 合并键」对照），广播与
// 认领各挂一订阅。

// PublishInstanceStarted 直接发布进程启动事件（biz.EventBus 契约）：发布
// 语句独立提交，不经业务事务；实例身份随载荷走、元数据透传便于运维排查。
// 必须在消费循环就绪后发布（广播基线锚定 Runner Start，宿主任务在 Start
// 内紧随消费循环启动发布）。
func (b *Bus) PublishInstanceStarted(ctx context.Context, instanceID, appID string, startedAt time.Time) error {
	return instanceStartedEvent.Publish(ctx, b.publisher, instanceStartedPayload{
		InstanceID: instanceID,
		AppID:      appID,
		StartedAt:  startedAt.UTC(),
	}, go_event.WithMetadata(map[string]string{
		"instance_id": instanceID,
		"app_id":      appID,
	}))
}

// SubscribeInstanceStartedBroadcast 广播订阅进程启动事件（biz.EventBus
// 契约）：发完即忘，失败记日志跳过。
func (b *Bus) SubscribeInstanceStartedBroadcast(h biz.InstanceStartedHandler) error {
	return instanceStartedEvent.SubscribeBroadcast(b.runner, b.handleInstanceStarted(h))
}

// SubscribeInstanceStartedClaim 认领订阅进程启动事件（biz.EventBus 契约）：
// at-least-once，消费者身份见 instanceStartedConsumer（认领订阅显式自带
// 身份，不沿用 Runner 缺省）。
func (b *Bus) SubscribeInstanceStartedClaim(h biz.InstanceStartedHandler) error {
	return instanceStartedEvent.SubscribeClaim(b.runner, b.handleInstanceStarted(h),
		go_event.WithConsumerType(instanceStartedConsumer))
}

// handleInstanceStarted 把事件库信封折叠为强类型领域消息：事件 ID 与发生
// 时刻随消息透出，payload 承载实例身份与启动时刻。
func (b *Bus) handleInstanceStarted(h biz.InstanceStartedHandler) go_event.Handler[instanceStartedPayload] {
	return func(ctx context.Context, e go_event.Envelope[instanceStartedPayload]) error {
		return h.HandleInstanceStarted(ctx, biz.InstanceStarted{
			EventID:    e.ID,
			OccurredAt: e.OccurredAt,
			InstanceID: e.Payload.InstanceID,
			AppID:      e.Payload.AppID,
			StartedAt:  e.Payload.StartedAt,
		})
	}
}

// handleDocumentIndex 把事件库信封折叠为强类型领域消息：事件 ID 与发生
// 时刻是消费侧幂等 CAS 的事实来源，payload 承载操作者身份与目标条目。
func (b *Bus) handleDocumentIndex(h biz.DocumentIndexHandler) go_event.Handler[documentIndexPayload] {
	return func(ctx context.Context, e go_event.Envelope[documentIndexPayload]) error {
		ctx, cancel := context.WithTimeout(ctx, documentIndexProcessTimeout)
		defer cancel()
		return h.HandleDocumentIndex(ctx, biz.DocumentIndexRequest{
			TenantID:    e.Payload.TenantID,
			UserID:      e.Payload.UserID,
			DocumentID:  e.Payload.DocumentID,
			EventID:     e.ID,
			RequestedAt: e.OccurredAt,
		})
	}
}

// Start 启动消费循环（biz.EventBus 契约）：poll 命令与唤醒信号
// 驱动认领，后台运行立即返回。
func (b *Bus) Start(ctx context.Context) error {
	return b.runner.Start(ctx)
}

// Stop 优雅停机（biz.EventBus 契约）：等待在途处理完成，ctx 到
// 期兜底放行（未完成的租约待接管，at-least-once 正常表现）。
func (b *Bus) Stop(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, busStopGrace)
	defer cancel()
	return b.runner.Stop(ctx)
}

// AppendDocumentIndexEvent 在调用方业务事务内追加知识条目索引请求事件
// （pg_sqlc.IndexEventAppender 契约，outbox——提交/回滚归调用方）：载荷
// 携带操作者身份与目标条目，metadata 透传租户便于运维排查，合并键按
// 「租户 + 条目」作用域（同键短期多次发布只消费最新一次）。每次发布生成
// 新事件 ID（合并投递与幂等 Append 正交：同 ID 重复发布不触发取代），随
// ID 返回发生时刻——目录行的幂等/时间字段与事件行同源。
func (b *Bus) AppendDocumentIndexEvent(ctx context.Context, tx pgxTx, tenantID string, userID, documentID int64) (string, time.Time, error) {
	id, err := newEventID()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("eventbus: generate event id: %w", err)
	}
	occurred := time.Now().UTC()
	payload, err := encodePayload(documentIndexPayload{
		TenantID:   tenantID,
		UserID:     userID,
		DocumentID: documentID,
	})
	if err != nil {
		return "", time.Time{}, err
	}
	if err := b.store.TransactionalAppender.AppendTx(ctx, tx, go_event.RawEnvelope{
		ID:          id,
		Type:        documentIndexEventName,
		Payload:     payload,
		Metadata:    map[string]string{"tenant_id": tenantID},
		OccurredAt:  occurred,
		CoalesceKey: documentIndexCoalesceKey(tenantID, documentID),
	}); err != nil {
		return "", time.Time{}, fmt.Errorf("eventbus: append document index event: %w", err)
	}
	return id, occurred, nil
}

// newEventID 生成事件 ID：crypto/rand 16 字节 hex（与事件库缺省 ID 生成
// 同口径）。合并投递场景必须每次发布新 ID，不能用业务键固定 ID。
func newEventID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
