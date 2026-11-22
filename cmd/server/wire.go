//go:build wireinject
// +build wireinject

package main

import (
	"log/slog"
	"time"

	"grape/internal/agent"
	"grape/internal/biz"
	"grape/internal/conf"
	"grape/internal/data"
	"grape/internal/middleware"
	"grape/internal/ops"
	"grape/internal/server"
	"grape/internal/service"
	"grape/internal/task"
	"grape/internal/telemetry"
	"grape/pkg/secret"

	"github.com/go-kratos/kratos/v3"
	"github.com/google/wire"
)

// wireApp 装配 Kratos 应用。instanceID 是进程实例 ID（IP-PID 形态）、
// appID 是 Kratos 应用 ID、startedAt 是进程启动时刻——进程启动事件
// 载荷的三个同源值。
func wireApp(confServer *conf.Server, confData *conf.Data, confAuth *conf.Auth, confAgent *conf.Agent, confVector *conf.Vector, confTelemetry *conf.Telemetry, confOss *conf.OSS, confDocParse *conf.DocParse, confEvent *conf.Event, secretRegistry *secret.Registry, logger *slog.Logger, instanceID task.InstanceID, appID task.AppID, startedAt time.Time) (*kratos.App, func(), error) {
	panic(wire.Build(server.ProviderSet, middleware.ProviderSet, ops.ProviderSet, data.ProviderSet, biz.ProviderSet, service.ProviderSet, agent.ProviderSet, task.ProviderSet, telemetry.ProviderSet, defaultTenantID, newApp))
}
