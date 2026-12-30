package pg_sqlc

import (
	"grape/internal/biz"

	"github.com/google/wire"
)

// ProviderSet 是 pg_sqlc 能力（关系存储）的 Wire 依赖注入集合。向量存储
// 与内嵌 OSS 在 vector / oss 子包，其 ProviderSet 与本集合并列聚合；本包
// 提供它们依赖的 *Data、检索留痕与管线调用日志仓储、模型目录（文本模型
// + 嵌入空间解析）、OSS 端点解析与模型密钥加解密设施。运维库句柄
// NewOpsData 经框架清理接管面（NewAgentSessionMaintenance）消费。
var ProviderSet = wire.NewSet(
	NewData, NewOpsData, NewUserRepo, NewAssignmentOptionRepo, NewDeptRepo,
	NewUserGroupRepo, NewRoleRepo, NewMenuRepo, NewDictRepo, NewConfigRepo,
	NewTenantConfigRepo, NewFeatureFlagRepo, NewTranslationRepo, NewTenantRepo,
	NewPlatformTenantGuard, NewSessionRepo, NewAuditLogRepo, NewRetrievalLogRepo,
	NewPipelineCallLogRepo, NewAuditRepo, NewGrantRepo, NewDialogueRepo, NewPermissionRepo,
	NewTaskRunRepo,
	NewQuerySchemaRepo, NewDiagnostics, NewSessionMaintenance, NewKnowledgeIndexMaintenance,
	NewModelCatalog,
	NewSecretCipher, NewKnowledgeRepo, NewKnowledgeFileRepo, NewModelRepo,
	NewOSSConfigResolver, NewPgsqlcFacilityMaintenances, NewAgentSessionMaintenance,
	wire.Bind(new(biz.TextModelCatalog), new(*modelResolver)),
	wire.Bind(new(biz.EmbedderResolver), new(*modelResolver)),
	wire.Bind(new(biz.RerankModelCatalog), new(*modelResolver)),
	wire.Bind(new(biz.OSSConfigResolver), new(*ossConfigResolver)),
)

// NewPgsqlcFacilityMaintenances 聚合本包的设施维护面（会话清理 + 知识条目
// 索引扫尾 + 框架会话存储 TTL 清理接管）：三个提供者同为
// biz.FacilityMaintenance 实现，wire 按类型装配无法区分同型参数，聚合收
// 在包内、以具体类型区分。框架清理接管面经 OpsData 读写（无租户身份，
// BYPASSRLS 豁免 agent schema 五表策略）。
func NewPgsqlcFacilityMaintenances(session biz.FacilityMaintenance, knowledgeIndex *knowledgeIndexMaintenance, agentSession *agentSessionMaintenance) []biz.FacilityMaintenance {
	return []biz.FacilityMaintenance{session, knowledgeIndex, agentSession}
}
