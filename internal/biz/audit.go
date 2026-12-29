package biz

import (
	"context"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"go.opentelemetry.io/otel/trace"

	"grape/pkg/redact"
)

// Agent 业务审计：工具调用审计与授权确认审计的领域契约。写入侧供 Agent
// 运行面的工具执行与 ack 决定路径调用，查询侧供运维复现视图的手写端点
// 消费。摘要脱敏在用例内完成，与检索留痕装饰器共用 pkg/redact 注册表。

// 审计记录的领域取值。工具调用终态一次调用一行；人工确认决定为
// approved/denied，系统决定为 auto/auto_deny 或来源命名空间
// {name}_auto/{name}_deny；决定路径 live/recovery 仅人工、auto 仅系统；
// remember 仅人工 approved 可携带（空串即未记住）。词形规则、配对不变量
// 与脱敏口径见 replay.md 与 README「关键文件导览」。
const (
	ToolCallStatusSuccess = "success"
	ToolCallStatusError   = "error"

	ConfirmationDecisionApproved = "approved"
	ConfirmationDecisionDenied   = "denied"

	// ConfirmationDecisionAuto / ConfirmationDecisionAutoDeny 是无来源的
	// 系统决定；有来源的词形经 SystemDecision 构造（{source}_auto /
	// {source}_deny）。
	ConfirmationDecisionAuto     = "auto"
	ConfirmationDecisionAutoDeny = "auto_deny"

	ConfirmationPathLive     = "live"
	ConfirmationPathRecovery = "recovery"
	// ConfirmationPathAuto 是系统决定的生效路径：授权在评估管线内自动
	// 终结（层级放行/拒绝、策略判定、许可命中、取消/持久化失败结算）。
	ConfirmationPathAuto = "auto"

	ConfirmationRememberSession = "session"
	ConfirmationRememberGlobal  = "global"
)

// 决定词表的未导出构造件：来源命名空间后缀与 decision 列宽。
const (
	decisionAutoSuffix = "_auto"
	decisionDenySuffix = "_deny"
	// decisionColumnWidth 是 decision 列宽（schema 的 varchar(16) 无
	// CHECK），系统决定的模式校验在此把门。
	decisionColumnWidth = 16
)

// SystemDecision 构造系统决定词形：无来源为 auto / auto_deny，有来源为
// 来源命名空间 {source}_auto / {source}_deny。来源名不合法（词形校验见
// validSystemSourceName）或总长超列宽返回 false——调用方按「无法构造
// 合法决定」处理（fail-closed），禁止静默改写来源名。
func SystemDecision(source string, allowed bool) (string, bool) {
	if source == "" {
		if allowed {
			return ConfirmationDecisionAuto, true
		}
		return ConfirmationDecisionAutoDeny, true
	}
	if !validSystemSourceName(source) || len(source)+len(decisionAutoSuffix) > decisionColumnWidth {
		return "", false
	}
	if allowed {
		return source + decisionAutoSuffix, true
	}
	return source + decisionDenySuffix, true
}

// isSystemDecision 判定决定是否为系统决定词形：无来源 auto / auto_deny，
// 或来源命名空间 {name}_auto / {name}_deny——name 小写字母开头、仅含
// [a-z0-9_]、name ≠ auto（否则 {auto}_deny 与无来源的 auto_deny 词形
// 冲突）、decision 总长 ≤ decisionColumnWidth。词形非法（含来源名不
// 合法的伪系统形态）一律 false，交由人工封闭值校验拒绝。
func isSystemDecision(decision string) bool {
	if decision == ConfirmationDecisionAuto || decision == ConfirmationDecisionAutoDeny {
		return true
	}
	name, ok := strings.CutSuffix(decision, decisionAutoSuffix)
	if !ok {
		name, ok = strings.CutSuffix(decision, decisionDenySuffix)
	}
	return ok && validSystemSourceName(name) && len(decision) <= decisionColumnWidth
}

// validSystemSourceName 校验来源命名空间的名字段：小写字母开头、仅含
// 小写字母/数字/下划线，且不得为 auto。
func validSystemSourceName(name string) bool {
	if name == "" || name == ConfirmationDecisionAuto {
		return false
	}
	for i, r := range name {
		switch {
		case i == 0:
			if r < 'a' || r > 'z' {
				return false
			}
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
		default:
			return false
		}
	}
	return true
}

// 审计列宽与摘要上限：与 schema/95_agent_audit.sql 的列注释一致。
// 摘要列是 text，长度约束由应用层在本文件执行（超限截断），不设数据库
// CHECK——上限调整不伴随存量行迁移。
const (
	// auditIDColumnWidth 是 ID 类字符串列的统一上限（tool_call_id /
	// confirmation_id / decided_by）。
	auditIDColumnWidth = 128
	// auditSessionColumnWidth 是 session_id 列宽上限。
	auditSessionColumnWidth = 255
	// auditTraceColumnWidth 是 trace_id / decision_trace_id 列宽上限
	//（OTel 32 位十六进制 32 字符，列宽留余量）。
	auditTraceColumnWidth = 64
	// AuditSummaryMaxRunes 是参数/结果摘要的截断上限（rune 计）：脱敏后的
	// 兜底截断，防非标准注册表把超长原文送进审计表。
	AuditSummaryMaxRunes = 4096
)

// 审计查询的分页口径：默认页大小与单页上限取 @page 的全局缺省
// （sqlc.yaml 的 page_default/page_max：20/200）；offset 非负。
const (
	auditDefaultPageSize = 20
	auditMaxPageSize     = 200
)

// 审计域的类型化错误。审计端点为手写 JSON 端点（无 proto reason 枚举），
// reason 使用域内字面量；语义与生成端点的枚举错误一致。
var (
	// ErrAuditInvalidArgument 表示审计写入/查询的入参非法。
	ErrAuditInvalidArgument = kratoserrors.BadRequest("AGENT_AUDIT_INVALID_ARGUMENT", "invalid audit argument")
	// ErrAuditNotFound 表示审计记录不存在或不在调用者租户范围内——两者
	// 不区分，不泄露存在性。
	ErrAuditNotFound = kratoserrors.NotFound("AGENT_AUDIT_NOT_FOUND", "audit record not found")
)

// ToolCallRecordInput 是一次工具调用审计的写入入参：摘要字段收未脱敏
// 原文，由用例在落库前消费脱敏注册表并截断。身份不是入参——实现从认证
// ctx 提取（与 VectorStore 同一纪律），杜绝请求侧伪造归属；链路事实以
// ctx 为缺省，仅恢复路径代执行行经 TraceID 显式回填发起运行的链路。
type ToolCallRecordInput struct {
	// SessionID 是框架会话 ID；agent 恢复路径外的场景可为空。
	SessionID string
	// TraceID 是链路事实的显式覆盖：恢复路径代执行行回填发起运行的链路
	//（ack Payload 的 originTraceId，与关联确认行同值）；空串时从认证
	// ctx 的 SpanContext 取（缺省路径，写入 ctx 即运行链路）。
	TraceID string
	// ToolCallID 是模型生成的工具调用 ID，租户内唯一。
	ToolCallID string
	// ToolName 是工具名。
	ToolName string
	// ArgumentsSummary 是参数摘要原文（写入前脱敏 + 截断）。
	ArgumentsSummary string
	// ResultSummary 是结果摘要原文（写入前脱敏 + 截断）。
	ResultSummary string
	// RetryCount 是重试次数：框架可采集时记实际值，不可采集时记 0
	//（框架不暴露重试计数，口径见根目录 operations.md）。
	RetryCount int32
	// DurationMS 是最终一次执行的耗时（毫秒）；未知留 0，落库为 NULL。
	DurationMS int64
	// Status 是调用终态：ToolCallStatusSuccess / ToolCallStatusError。
	Status string
}

// ConfirmationRecordInput 是一次授权确认审计的写入入参（终态决定）。
// 身份从认证 ctx 提取；DecidedBy 收 ack 网关的决定人字符串（userKey
// 编码），live 与 recovery 路径都必须提供。链路事实双列拆分：TraceID
// 是发起工具调用的运行链路（显式入参，缺失如实留空），决定请求自身的
// 链路由实现从写入 ctx 提取（DecisionTraceID），两者不再混用一列。
type ConfirmationRecordInput struct {
	// TraceID 是发起工具调用的运行链路：人工决定行取 ack Payload 的
	// originTraceId，系统决定行取评估 ctx 的 SpanContext；链路事实缺失
	// 时如实留空，落库为 NULL——不回退到写入请求的链路。
	TraceID string
	// ConfirmationID 是确认 ID（ack Payload，与工具调用 ID 同源）。
	ConfirmationID string
	// SessionID 是确认所属会话 ID，必填。
	SessionID string
	// ToolCallID 是关联的工具调用 ID；可空（ack Payload 未携带时）。
	ToolCallID string
	// ToolName 是被确认的工具名。
	ToolName string
	// Decision 是决定：人工封闭值 approved / denied，或系统决定词形
	// （auto / auto_deny / {name}_auto / {name}_deny）。
	Decision string
	// Remember 是记住作用域：空串=未记住、session / global；仅人工批准
	// （approved）可携带，拒绝与系统决定恒空。
	Remember string
	// Path 是决定生效路径：人工决定为 live / recovery，系统决定恒 auto。
	Path string
	// DecidedBy 是决定人（ack 身份字符串，userKey 编码）；系统决定行取
	// 运行属主身份。
	DecidedBy string
}

// ToolCallAudit 是工具调用审计的领域模型（读侧完整行）。
type ToolCallAudit struct {
	ID               int64
	TenantID         string
	UserID           int64
	TraceID          string
	SessionID        string
	ToolCallID       string
	ToolName         string
	ArgumentsSummary string
	ResultSummary    string
	RetryCount       int32
	DurationMS       int64 // 0 表示未记录
	Status           string
	CalledAt         time.Time
}

// ConfirmationAudit 是授权确认审计的领域模型（读侧完整行）。
type ConfirmationAudit struct {
	ID              int64
	TenantID        string
	UserID          int64
	TraceID         string // 发起工具调用的运行链路
	DecisionTraceID string // 写入请求自身的链路（人工决定行即决定请求）
	ConfirmationID  string
	SessionID       string
	ToolCallID      string
	ToolName        string
	Decision        string
	Remember        string // 空串表示未记住
	Path            string
	DecidedBy       string
	DecidedAt       time.Time
}

// AuditFilter 是审计查询的过滤与分页参数：租户边界不在此列（实现从
// 认证 ctx 提取，与写入侧同一纪律）。SessionID 为空表示不过滤；
// Limit 为 0 时取默认页大小。
type AuditFilter struct {
	SessionID string
	Limit     int
	Offset    int
}

// ToolCallAuditList 是工具调用审计的分页信封。
type ToolCallAuditList struct {
	Items []*ToolCallAudit
	Total int64
}

// ConfirmationAuditList 是授权确认审计的分页信封。
type ConfirmationAuditList struct {
	Items []*ConfirmationAudit
	Total int64
}

// AuditRepo 是审计读写的仓储契约，由 data 层实现；写入与查询都绑定
// 认证身份（IdentityTx，每事务 set_config('app.tenant_id', ..., true)），
// 身份从 ctx 提取，契约不接收身份参数。
type AuditRepo interface {
	// AppendToolCall 写入一条工具调用审计。
	AppendToolCall(ctx context.Context, rec *ToolCallAudit) error
	// AppendConfirmation 写入一条授权确认审计。
	AppendConfirmation(ctx context.Context, rec *ConfirmationAudit) error
	// AppendBatch 在同一事务内原子写入批量组合（两参至少一个非空，校验在
	// 用例侧完成）；单行写入 AppendToolCall / AppendConfirmation 是其退化形。
	AppendBatch(ctx context.Context, tool *ToolCallAudit, confirmation *ConfirmationAudit) error
	// ListToolCalls 分页查询工具调用审计（时间倒序）。
	ListToolCalls(ctx context.Context, filter *AuditFilter) (*ToolCallAuditList, error)
	// ListConfirmations 分页查询授权确认审计（时间倒序）。
	ListConfirmations(ctx context.Context, filter *AuditFilter) (*ConfirmationAuditList, error)
	// GetToolCall 按工具调用 ID 点查；不存在或跨租户返回 ErrAuditNotFound。
	GetToolCall(ctx context.Context, toolCallID string) (*ToolCallAudit, error)
	// GetConfirmation 按确认 ID 点查；不存在或跨租户返回 ErrAuditNotFound。
	GetConfirmation(ctx context.Context, confirmationID string) (*ConfirmationAudit, error)
}

// TraceIDFromContext 从 ctx 的 SpanContext 提取链路 ID（链路中间件注入，
// 遥测开关关闭时 SpanContext 仍恒在）。无链路事实返回空串，
// 落库为 NULL——链路缺失如实留空，不伪造。
func TraceIDFromContext(ctx context.Context) string {
	if sc := trace.SpanContextFromContext(ctx); sc.HasTraceID() {
		return sc.TraceID().String()
	}
	return ""
}

// AuditUsecase 是审计写入/查询的领域用例：入参校验、身份与链路事实
// 提取、摘要脱敏与截断都在这里落地，仓储只见可落库的形态。
type AuditUsecase struct {
	repo     AuditRepo
	registry *redact.Registry
}

// NewAuditUsecase 构造审计用例：registry 是与检索留痕装饰器共用的脱敏
// 注册表（单一代码点，经 wire 提供同一实例；data 层 debug 日志 tracer
// 自建同默认值实例，非同一实例）。
func NewAuditUsecase(repo AuditRepo, registry *redact.Registry) *AuditUsecase {
	return &AuditUsecase{repo: repo, registry: registry}
}

// RecordToolCall 记录一次工具调用审计。身份缺失按未认证 fail-closed；
// 脱敏类别未登记时放行原值但保留截断兜底（见 redactSummary）。
func (uc *AuditUsecase) RecordToolCall(ctx context.Context, in *ToolCallRecordInput) error {
	rec, err := uc.buildToolCall(ctx, in)
	if err != nil {
		return err
	}
	return uc.repo.AppendToolCall(ctx, rec)
}

// RecordConfirmation 记录一次授权确认审计（终态决定）。
func (uc *AuditUsecase) RecordConfirmation(ctx context.Context, in *ConfirmationRecordInput) error {
	rec, err := uc.buildConfirmation(ctx, in)
	if err != nil {
		return err
	}
	return uc.repo.AppendConfirmation(ctx, rec)
}

// RecordToolCallWithConfirmation 在同一事务内写入工具调用与授权确认的
// 组合（写工具触发确认卡的典型场景）；两者至少一个非空，审计行与工具
// 执行结果要么都落库要么都不落库。
func (uc *AuditUsecase) RecordToolCallWithConfirmation(ctx context.Context, tool *ToolCallRecordInput, confirmation *ConfirmationRecordInput) error {
	if tool == nil && confirmation == nil {
		return ErrAuditInvalidArgument
	}
	var toolRec *ToolCallAudit
	var confRec *ConfirmationAudit
	if tool != nil {
		rec, err := uc.buildToolCall(ctx, tool)
		if err != nil {
			return err
		}
		toolRec = rec
	}
	if confirmation != nil {
		rec, err := uc.buildConfirmation(ctx, confirmation)
		if err != nil {
			return err
		}
		confRec = rec
	}
	return uc.repo.AppendBatch(ctx, toolRec, confRec)
}

// ListToolCalls 分页查询工具调用审计（时间倒序）。身份缺失按未认证
// fail-closed：读面与写面同一纪律，查询只以认证身份发生。
func (uc *AuditUsecase) ListToolCalls(ctx context.Context, filter *AuditFilter) (*ToolCallAuditList, error) {
	if _, ok := IdentityFromContext(ctx); !ok {
		return nil, ErrSessionInvalid
	}
	f, err := auditFilterOf(filter)
	if err != nil {
		return nil, err
	}
	return uc.repo.ListToolCalls(ctx, f)
}

// ListConfirmations 分页查询授权确认审计（时间倒序）。
func (uc *AuditUsecase) ListConfirmations(ctx context.Context, filter *AuditFilter) (*ConfirmationAuditList, error) {
	if _, ok := IdentityFromContext(ctx); !ok {
		return nil, ErrSessionInvalid
	}
	f, err := auditFilterOf(filter)
	if err != nil {
		return nil, err
	}
	return uc.repo.ListConfirmations(ctx, f)
}

// GetToolCall 按工具调用 ID 点查。
func (uc *AuditUsecase) GetToolCall(ctx context.Context, toolCallID string) (*ToolCallAudit, error) {
	if _, ok := IdentityFromContext(ctx); !ok {
		return nil, ErrSessionInvalid
	}
	if strings.TrimSpace(toolCallID) == "" {
		return nil, ErrAuditInvalidArgument
	}
	return uc.repo.GetToolCall(ctx, toolCallID)
}

// GetConfirmation 按确认 ID 点查。
func (uc *AuditUsecase) GetConfirmation(ctx context.Context, confirmationID string) (*ConfirmationAudit, error) {
	if _, ok := IdentityFromContext(ctx); !ok {
		return nil, ErrSessionInvalid
	}
	if strings.TrimSpace(confirmationID) == "" {
		return nil, ErrAuditInvalidArgument
	}
	return uc.repo.GetConfirmation(ctx, confirmationID)
}

// buildToolCall 校验写入入参并补齐身份与链路事实、完成摘要脱敏截断。
func (uc *AuditUsecase) buildToolCall(ctx context.Context, in *ToolCallRecordInput) (*ToolCallAudit, error) {
	if in == nil {
		return nil, ErrAuditInvalidArgument
	}
	switch {
	case strings.TrimSpace(in.ToolCallID) == "" || len(in.ToolCallID) > auditIDColumnWidth:
		return nil, ErrAuditInvalidArgument
	case strings.TrimSpace(in.ToolName) == "" || len(in.ToolName) > auditIDColumnWidth:
		return nil, ErrAuditInvalidArgument
	case in.Status != ToolCallStatusSuccess && in.Status != ToolCallStatusError:
		return nil, ErrAuditInvalidArgument
	case len(in.TraceID) > auditTraceColumnWidth:
		return nil, ErrAuditInvalidArgument
	case in.RetryCount < 0 || in.DurationMS < 0:
		return nil, ErrAuditInvalidArgument
	case in.DurationMS > math.MaxInt32:
		// duration_ms 列是 int4：超列宽的耗时按入参非法拒绝，让
		// 异常输入显式失败而非静默回绕。
		return nil, ErrAuditInvalidArgument
	case len(in.SessionID) > auditSessionColumnWidth:
		return nil, ErrAuditInvalidArgument
	}
	auth, ok := IdentityFromContext(ctx)
	if !ok {
		return nil, ErrSessionInvalid
	}
	traceID := in.TraceID
	if traceID == "" {
		traceID = TraceIDFromContext(ctx)
	}
	return &ToolCallAudit{
		UserID:           auth.UserID,
		TraceID:          traceID,
		SessionID:        in.SessionID,
		ToolCallID:       in.ToolCallID,
		ToolName:         in.ToolName,
		ArgumentsSummary: uc.redactSummary(redact.CategoryToolParam, in.ArgumentsSummary),
		ResultSummary:    uc.redactSummary(redact.CategoryRetrieval, in.ResultSummary),
		RetryCount:       in.RetryCount,
		DurationMS:       in.DurationMS,
		Status:           in.Status,
	}, nil
}

// buildConfirmation 校验写入入参并补齐身份与链路事实。决定与生效路径
// 一一配对：人工决定恒走 live / recovery，系统决定恒走 auto，交叉配对
// 与词表外取值一律入参非法；remember 仍只属于人工批准（approved）——
// 系统决定不产生许可、拒绝不记住（ack 对拒绝静默忽略 remember）。
func (uc *AuditUsecase) buildConfirmation(ctx context.Context, in *ConfirmationRecordInput) (*ConfirmationAudit, error) {
	if in == nil {
		return nil, ErrAuditInvalidArgument
	}
	switch {
	case strings.TrimSpace(in.ConfirmationID) == "" || len(in.ConfirmationID) > auditIDColumnWidth:
		return nil, ErrAuditInvalidArgument
	case in.SessionID == "" || len(in.SessionID) > auditSessionColumnWidth:
		return nil, ErrAuditInvalidArgument
	case len(in.ToolCallID) > auditIDColumnWidth:
		return nil, ErrAuditInvalidArgument
	case strings.TrimSpace(in.ToolName) == "" || len(in.ToolName) > auditIDColumnWidth:
		return nil, ErrAuditInvalidArgument
	case in.DecidedBy == "" || len(in.DecidedBy) > auditIDColumnWidth:
		return nil, ErrAuditInvalidArgument
	case len(in.TraceID) > auditTraceColumnWidth:
		return nil, ErrAuditInvalidArgument
	}
	// 决定词表与生效路径的配对校验：人工决定（approved / denied）恒走
	// live / recovery；系统决定（auto 词形）恒走 auto。既非人工封闭值
	// 也非合法系统词形的取值（含来源名不合法的伪系统形态）一律非法。
	human := in.Decision == ConfirmationDecisionApproved || in.Decision == ConfirmationDecisionDenied
	switch {
	case human:
		if in.Path != ConfirmationPathLive && in.Path != ConfirmationPathRecovery {
			return nil, ErrAuditInvalidArgument
		}
	case isSystemDecision(in.Decision):
		if in.Path != ConfirmationPathAuto {
			return nil, ErrAuditInvalidArgument
		}
	default:
		return nil, ErrAuditInvalidArgument
	}
	switch {
	case in.Remember != "" && in.Decision != ConfirmationDecisionApproved:
		// remember 只属于人工批准：拒绝与系统决定恒「未记住」。
		return nil, ErrAuditInvalidArgument
	case in.Remember != "" && in.Remember != ConfirmationRememberSession && in.Remember != ConfirmationRememberGlobal:
		return nil, ErrAuditInvalidArgument
	}
	auth, ok := IdentityFromContext(ctx)
	if !ok {
		return nil, ErrSessionInvalid
	}
	return &ConfirmationAudit{
		UserID:          auth.UserID,
		TraceID:         in.TraceID,
		DecisionTraceID: TraceIDFromContext(ctx),
		ConfirmationID:  in.ConfirmationID,
		SessionID:       in.SessionID,
		ToolCallID:      in.ToolCallID,
		ToolName:        in.ToolName,
		Decision:        in.Decision,
		Remember:        in.Remember,
		Path:            in.Path,
		DecidedBy:       in.DecidedBy,
	}, nil
}

// redactSummary 按类别消费脱敏注册表并做长度兜底。未登记类别放行原值但
// 保留截断：审计目的是留痕，因脱敏语义未声明而丢弃整行比落一条已截断
// 原文危害更大；已登记输出同样过上限。装配方补齐类别后自动全量生效。
func (uc *AuditUsecase) redactSummary(category, value string) string {
	if value == "" {
		return ""
	}
	if uc.registry != nil {
		redacted, _ := uc.registry.Redact(category, value)
		value = redacted
	}
	return truncateAuditSummary(value)
}

// truncateAuditSummary 按 rune 截断到 AuditSummaryMaxRunes（多字节字符
// 不劈开），尾部以标记说明发生了截断，便于审计侧识别不完整摘要。
func truncateAuditSummary(value string) string {
	if utf8.RuneCountInString(value) <= AuditSummaryMaxRunes {
		return value
	}
	runes := []rune(value)
	return string(runes[:AuditSummaryMaxRunes]) + "...(truncated)"
}

// auditFilterOf 归一查询过滤：页大小缺省、上限与 offset 非负校验在
// biz 落地（fail-closed，不静默截断）。
func auditFilterOf(filter *AuditFilter) (*AuditFilter, error) {
	f := &AuditFilter{}
	if filter != nil {
		*f = *filter
	}
	f.SessionID = strings.TrimSpace(f.SessionID)
	if len(f.SessionID) > auditSessionColumnWidth {
		return nil, ErrAuditInvalidArgument
	}
	if f.Limit == 0 {
		f.Limit = auditDefaultPageSize
	}
	if f.Limit < 0 || f.Limit > auditMaxPageSize || f.Offset < 0 {
		return nil, ErrAuditInvalidArgument
	}
	return f, nil
}
