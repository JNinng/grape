// Package data 是存储基础设施集合：关系存储、缓存、发号、分布式锁等，
// 一能力一子目录，目录内自包含（装配、实现、声明资产、生成产物）。
package data

import (
	"log/slog"

	"github.com/google/wire"

	"grape/internal/biz"
	"grape/internal/conf"
	"grape/internal/data/docparse"
	"grape/internal/data/eventbus"
	"grape/internal/data/gsetokenizer"
	"grape/internal/data/openaicompleter"
	"grape/internal/data/openaiembedder"
	"grape/internal/data/openaireranker"
	"grape/internal/data/ossclient"
	pgsqlc "grape/internal/data/pg_sqlc"
	"grape/internal/data/pg_sqlc/oss"
	"grape/internal/data/pg_sqlc/vector"
)

// ProviderSet 是 data 层的 Wire 依赖注入集合，也是存储后端选择点：
// 关系存储后端为 pg_sqlc，经编译期静态方式选定。事件设施（eventbus）
// 复用业务主库连接池（NewEventBus 适配），outbox 追加面与消费宿主两张
// 窄面经绑定暴露；设施维护面切片由 pg_sqlc 目录内聚合。
var ProviderSet = wire.NewSet(pgsqlc.ProviderSet, vector.ProviderSet, gsetokenizer.ProviderSet, oss.ProviderSet, openaiembedder.ProviderSet, openaicompleter.ProviderSet, openaireranker.ProviderSet, ossclient.ProviderSet, docparse.ProviderSet, NewFacilityDiagnostics, NewEventBus,
	wire.Bind(new(pgsqlc.IndexEventAppender), new(*eventbus.Bus)),
	wire.Bind(new(biz.KnowledgeEventBus), new(*eventbus.Bus)),
)

// NewEventBus 以业务主库连接池构造事件设施（go_event 封装）：事件表与
// 业务表同库，outbox 追加共用连接池。装配适配收在 data 层，eventbus
// 包自身不依赖 pg_sqlc。
func NewEventBus(d *pgsqlc.Data, c *conf.Event, logger *slog.Logger) (*eventbus.Bus, func(), error) {
	return eventbus.NewBus(d.Pool(), c, logger)
}

// NewFacilityDiagnostics 聚合各能力目录的诊断面实现（biz.FacilityDiagnostics）。
// data 是设施聚合点：新设施（如缓存）落地诊断面时在此追加参数与切片元素，
// 消费方（server 出口、task）只依赖设施无关的契约切片。
func NewFacilityDiagnostics(postgres biz.FacilityDiagnostics) []biz.FacilityDiagnostics {
	return []biz.FacilityDiagnostics{postgres}
}
