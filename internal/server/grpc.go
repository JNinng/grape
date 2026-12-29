package server

import (
	agentv1 "grape/api/agent/v1"
	auditv1 "grape/api/audit/v1"
	configv1 "grape/api/config/v1"
	dictv1 "grape/api/dict/v1"
	knowledgev1 "grape/api/knowledge/v1"
	modelv1 "grape/api/model/v1"
	orgv1 "grape/api/org/v1"
	permv1 "grape/api/perm/v1"
	queryv1 "grape/api/query/v1"
	sessionv1 "grape/api/session/v1"
	tenantv1 "grape/api/tenant/v1"
	userv1 "grape/api/user/v1"
	"grape/internal/conf"
	entrymw "grape/internal/middleware"
	"grape/internal/service"
	"grape/internal/telemetry"

	"github.com/go-kratos/kratos/contrib/otel/v3/tracing"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/recovery"
	"github.com/go-kratos/kratos/v3/transport/grpc"
)

// NewGRPCServer 构造 gRPC 服务器并注册各资源的 gRPC 服务。otel 中间件
// 在 telemetry.enabled 时入链，位置同 HTTP：链路中间件之内产生 server
// span，不可信 traceparent 已被链路中间件剥除。
func NewGRPCServer(c *conf.Server, tele *telemetry.Setup, traceMiddleware entrymw.TraceMiddleware, authMiddleware middleware.Middleware, auditMiddleware entrymw.OperationAuditMiddleware, permMiddleware entrymw.PermissionMiddleware, user *service.UserService, dept *service.DeptService, userGroup *service.UserGroupService, role *service.RoleService, menu *service.MenuService, dict *service.DictService, config *service.ConfigService, tenantConfig *service.TenantConfigService, featureFlag *service.FeatureFlagService, translation *service.TranslationService, tenant *service.TenantService, perm *service.PermissionService, session *service.SessionService, sessionAdmin *service.SessionAdminService, auditLog *service.AuditService, query *service.QueryService, agentPipelineCall *service.AgentPipelineCallService, knowledge *service.KnowledgeService, model *service.ModelService) *grpc.Server {
	mws := []middleware.Middleware{
		recovery.Recovery(),
		middleware.Middleware(traceMiddleware),
	}
	if tele.Enabled() {
		mws = append(mws, tracing.Server())
	}
	// 操作审计在认证之后、权限之前：身份已成立，权限拒绝（403）也入账。
	// 测试装配可不注入审计中间件（nil 跳过）。
	mws = append(mws, authMiddleware)
	if auditMiddleware != nil {
		mws = append(mws, middleware.Middleware(auditMiddleware))
	}
	mws = append(mws, middleware.Middleware(permMiddleware))
	var opts = []grpc.ServerOption{
		grpc.Middleware(mws...),
	}
	if c.Grpc.Network != "" {
		opts = append(opts, grpc.Network(c.Grpc.Network))
	}
	if c.Grpc.Addr != "" {
		opts = append(opts, grpc.Address(c.Grpc.Addr))
	}
	if c.Grpc.Timeout != nil {
		opts = append(opts, grpc.Timeout(c.Grpc.Timeout.AsDuration()))
	}
	srv := grpc.NewServer(opts...)
	userv1.RegisterUserServiceServer(srv, user)
	orgv1.RegisterDeptServiceServer(srv, dept)
	orgv1.RegisterUserGroupServiceServer(srv, userGroup)
	permv1.RegisterRoleServiceServer(srv, role)
	permv1.RegisterMenuServiceServer(srv, menu)
	dictv1.RegisterDictServiceServer(srv, dict)
	configv1.RegisterConfigServiceServer(srv, config)
	configv1.RegisterTenantConfigServiceServer(srv, tenantConfig)
	configv1.RegisterFeatureFlagServiceServer(srv, featureFlag)
	configv1.RegisterTranslationServiceServer(srv, translation)
	tenantv1.RegisterTenantServiceServer(srv, tenant)
	auditv1.RegisterSessionAdminServiceServer(srv, sessionAdmin)
	auditv1.RegisterAuditServiceServer(srv, auditLog)
	permv1.RegisterPermissionServiceServer(srv, perm)
	sessionv1.RegisterSessionServiceServer(srv, session)
	queryv1.RegisterQueryServiceServer(srv, query)
	agentv1.RegisterAgentPipelineCallServiceServer(srv, agentPipelineCall)
	knowledgev1.RegisterLibraryServiceServer(srv, knowledge)
	knowledgev1.RegisterDocumentServiceServer(srv, knowledge)
	modelv1.RegisterModelServiceServer(srv, model)
	return srv
}
