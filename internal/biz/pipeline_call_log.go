package biz

import (
	"context"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/jninng/sqlc_gen_dynamic/dynq"

	"grape/pkg/redact"
)

// Agent 管线调用日志：管线侧模型/类模型调用面（文本生成、向量化、检索
// 重排、外部文档解析）的证据链契约。写入侧由四个能力目录（openaicompleter /
// openaiembedder / openaireranker / docparse）经 PipelineCallObserver 观察面
// 消费——观察面在「解析出端点事实之后、调用终态（含 error）」构造写入
// 载体，用例完成身份与链路事实补齐、脱敏与截断后旁路落库；查询侧供系统
// 设置「管线调用日志」管理页的动态查询端点消费。agent 对话 LLM 不在本域：
// 会话事件流与 /agui/session-usage 已承载该面（见 replay.md），避免双写。

// 留痕行的领域取值：
//   - scenario：调用场景。由调用链路经 WithPipelineCallScene 在调用现场声明；
//     缺失时按实现声明的缺省回落（embed→embed_document、
//     completer→ingest_prefix、reranker→rerank；docparse 无回落，缺失
//     放弃该行），不伪造其他值。词表扩展在此追加常量并同步
//     schema/99_pipeline_call_log.sql 的列注释——表无 CHECK，词表由应用层
//     把门；
//   - status：调用终态。成功 / 失败（失败行同样留痕——尝试即证据，与
//     工具调用审计的终态口径一致）；空产出记 output 为空。
const (
	PipelineCallScenarioIngestSummary = "ingest_summary"
	PipelineCallScenarioIngestPrefix  = "ingest_prefix"
	PipelineCallScenarioEmbedDocument = "embed_document"
	PipelineCallScenarioEmbedQuery    = "embed_query"
	PipelineCallScenarioParseDocument = "parse_document"
	PipelineCallScenarioRerank        = "rerank"

	PipelineCallStatusSuccess = "success"
	PipelineCallStatusError   = "error"
)

// 留痕列宽与摘要上限：与 schema/99_pipeline_call_log.sql 的列注释一致。
// 摘要列是 text，长度约束由应用层在本文件执行（超限截断），不设数据库
// CHECK——上限调整不伴随存量行迁移。
const (
	pipelineCallTraceColumnWidth    = 32
	pipelineCallSessionColumnWidth  = 255
	pipelineCallScenarioColumnWidth = 32
	pipelineCallModelKeyColumnWidth = 128
	pipelineCallEndpointColumnWidth = 255
	// PipelineCallSummaryMaxRunes 是输入/输出摘要的截断上限（rune 计）：
	// 脱敏后的兜底截断，与审计摘要口径对齐（pkg/redact 的 pipeline_call
	// 类别同值）。
	PipelineCallSummaryMaxRunes = 4096
	// PipelineCallErrorMaxRunes 是失败错误摘要的截断上限（error 列
	// varchar(512)）。
	PipelineCallErrorMaxRunes = 512
)

// PipelineCallLogInvalidArgument 表示管线调用日志查询的入参非法（动态查询
// 协议非法等）；reason 取域内字符串形态，与 agent 审计/检索留痕端点同
// 口径。
var ErrPipelineCallInvalidArgument = kratoserrors.BadRequest("AGENT_PIPELINE_CALL_INVALID_ARGUMENT", "invalid pipeline call log argument")

// ValidPipelineCallScenario 报告场景取值是否命中词表（含空串——空串是过滤
// 面「不过滤」的合法形态，不是写入面；写入面的空场景由观察面在回落之后
// 校验，docparse 缺失场景在能力目录即放弃该行）。词表是 scenario 列的
// 应用层把门（表无 CHECK），词表扩展同步本函数与 schema 列注释。
func ValidPipelineCallScenario(scenario string) bool {
	switch scenario {
	case PipelineCallScenarioIngestSummary, PipelineCallScenarioIngestPrefix,
		PipelineCallScenarioEmbedDocument, PipelineCallScenarioEmbedQuery,
		PipelineCallScenarioParseDocument, PipelineCallScenarioRerank:
		return true
	}
	return false
}

// PipelineCallEntry 是一次管线调用的写入侧载体：四个能力目录在调用终态
// 构造，身份与租户不是入参——观察面从认证 ctx 提取（缺失放弃该行，
// fail-closed 不伪造归属）。InputSummary / OutputSummary / Error 收未
// 脱敏原文，脱敏与截断是观察面的落库前义务；Endpoint 收解析出的协议
// 路径完整 URL。
type PipelineCallEntry struct {
	// TraceID 是链路 ID（ctx SpanContext），由观察面补齐；无链路事实为
	// 空，落库 NULL——链路缺失如实留空，不伪造。
	TraceID string
	// SessionID 是 Agent 会话 ID（ctx 事实载体携带）；管线侧调用无会话
	// 事实为空，落库 NULL。
	SessionID string
	// Scenario 是调用场景（PipelineCallScenario* 常量）。空值由消费能力
	// 目录按其声明的缺省回落补齐；词表外取值在观察面放弃该行。
	Scenario string
	// ModelKey 是模型键（文本模型 model_key / 嵌入空间键），按解析现场
	// 原样留痕，不做注册表对账——失败尝试的原始声明正是排查换模型事故
	// 的证据。无模型事实为空，落库 NULL。
	ModelKey string
	// Endpoint 是调用端点（协议路径完整 URL）；端点事实缺失为空，落库
	// NULL。
	Endpoint string
	// DocumentID 是作用文档 ID（kb_document.id）；无文档事实为 0，落库
	// NULL。
	DocumentID int64
	// InputSummary 是输入摘要原文（prompt / 向量化文本 / 原件事实摘要）；
	// 写入前脱敏 + 截断。docparse 的原件字节不进本列（记事实摘要）。
	InputSummary string
	// OutputSummary 是输出摘要原文（生成文本 / 维度说明 / markdown 产物）；
	// 写入前脱敏 + 截断。空产出为空串。
	OutputSummary string
	// InputTokens 是输入 token 用量（端点 usage）；未上报为 0，落库 NULL。
	InputTokens int32
	// OutputTokens 是输出 token 用量（端点 usage）；未上报为 0，落库 NULL。
	OutputTokens int32
	// DurationMS 是调用耗时（毫秒）；未知留 0，落库 NULL。
	DurationMS int64
	// Status 是调用终态（PipelineCallStatus* 常量）。
	Status string
	// Error 是失败错误摘要原文（写入前脱敏 + 截断 512）；成功行为空。
	Error string
}

// PipelineCallLog 是管线调用日志的读侧完整行。InputSummary / OutputSummary /
// Error 是落库时已脱敏的形态；InputTokens / OutputTokens / DocumentID 的
// 0 值渲染 NULL（未上报 / 无文档事实）。行不带租户与会话事实：两者都是
// @internal 列（不进入动态查询投影），租户边界由 RLS 与入参身份承担，
// 会话列在管线侧调用中恒 NULL。
type PipelineCallLog struct {
	ID            int64
	UserID        int64
	TraceID       string
	Scenario      string
	ModelKey      string
	Endpoint      string
	DocumentID    int64
	InputSummary  string
	OutputSummary string
	InputTokens   int32
	OutputTokens  int32
	DurationMS    int64 // 0 表示未记录
	Status        string
	Error         string
	CreatedBy     int64
	CreatedAt     time.Time
}

// PipelineCallLogList 是管线调用日志仓储 List 返回的分页信封。
type PipelineCallLogList struct {
	Items      []*PipelineCallLog
	Total      *int64 // include_total=false 时为 nil
	HasMore    bool
	NextCursor string
}

// PipelineCallLogRepo 是管线调用日志读写的仓储契约，由 data 层实现；写入与
// 查询都绑定认证身份（IdentityTx，每事务 set_config('app.tenant_id',
// ..., true)），查询契约显式接收身份参数（与审计日志同形态）。表为追加
// 写，契约只有写入与动态 List 的最小面，没有更新/删除/点查。
type PipelineCallLogRepo interface {
	// Append 写入一条管线调用日志。
	Append(ctx context.Context, entry *PipelineCallEntry) error
	// List 按动态查询协议返回分页集合（租户内平铺视图，时间倒序缺省
	// 排序由 schema 注释的 @default_sort 声明）。
	List(ctx context.Context, auth Identity, q *dynq.Query) (*PipelineCallLogList, error)
}

// PipelineCallObserver 是管线调用日志的观察面挂点：四个能力目录在调用终态
// 调用，实现方（PipelineCallLogUsecase）负责身份补齐、脱敏截断与旁路写入。
// 观察面缺省 nil 即不留痕（能力目录零开销跳过）；观察不改变调用结果与
// 错误——写入失败只记日志，不反噬业务主流程。
type PipelineCallObserver interface {
	ObservePipelineCall(ctx context.Context, entry *PipelineCallEntry)
}

// pipelineCallWriteTimeout 是单次留痕写入的短超时预算：留痕是旁路观察面，
// 存储悬挂不得反噬业务主流程——超时后放弃该行并记日志。变量形态供测试
// 注入极短预算（生产恒为 5s，对齐审计写入的 auditWriteTimeout）。
var pipelineCallWriteTimeout = 5 * time.Second

// PipelineCallLogUsecase 是管线调用日志的查询用例兼观察面实现：查询侧的
// 入参校验与身份门禁在此落地；观察侧（ObservePipelineCall）按审计写入的
// 同一纪律旁路落库（身份缺失放弃、脱敏截断、独立短超时、失败只记日志）。
type PipelineCallLogUsecase struct {
	repo     PipelineCallLogRepo
	registry *redact.Registry
}

// NewPipelineCallLogUsecase 构造管线调用日志用例：registry 是与审计表、
// 检索留痕共用的脱敏注册表（单一代码点，经 wire 提供同一实例）；
// registry 为 nil 时按「放行原值 + 截断兜底」降级（与审计用例同口径）。
func NewPipelineCallLogUsecase(repo PipelineCallLogRepo, registry *redact.Registry) *PipelineCallLogUsecase {
	return &PipelineCallLogUsecase{repo: repo, registry: registry}
}

// 编译期断言：用例实现观察面接口，接线义务的形状约束在此固定。
var _ PipelineCallObserver = (*PipelineCallLogUsecase)(nil)

// ObservePipelineCall 记录一次管线调用日志（PipelineCallObserver 实现）。身份
// 缺失放弃该行（fail-closed 不伪造）；场景词表外与入参非法同样放弃；
// 写入走脱离请求生命周期的独立短超时 ctx（WithoutCancel 保留身份与链路
// 事实），错误与 panic 都只记日志、不向上传播——留痕不得反噬业务主流程。
func (uc *PipelineCallLogUsecase) ObservePipelineCall(ctx context.Context, entry *PipelineCallEntry) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("pipeline call log observer panicked", "panic", r)
		}
	}()
	if entry == nil {
		return
	}
	if _, ok := IdentityFromContext(ctx); !ok {
		slog.WarnContext(ctx, "pipeline call log dropped: no authenticated identity", "scenario", entry.Scenario)
		return
	}
	rec, err := uc.buildEntry(ctx, entry)
	if err != nil {
		slog.WarnContext(ctx, "pipeline call log dropped: invalid entry", "scenario", entry.Scenario, "error", err)
		return
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pipelineCallWriteTimeout)
	defer cancel()
	if err := uc.repo.Append(wctx, rec); err != nil {
		slog.WarnContext(wctx, "pipeline call log write failed", "scenario", rec.Scenario, "status", rec.Status, "error", err)
	}
}

// buildEntry 校验写入载体并补齐链路事实、完成摘要脱敏截断。场景与状态
// 必须命中词表常量（应用层把门，表无 CHECK）；列宽超限按载体非法拒绝——
// 异常输入显式放弃该行而非静默改写（留痕不伪造）。
func (uc *PipelineCallLogUsecase) buildEntry(ctx context.Context, in *PipelineCallEntry) (*PipelineCallEntry, error) {
	switch {
	case !ValidPipelineCallScenario(in.Scenario) || len(in.Scenario) > pipelineCallScenarioColumnWidth:
		return nil, ErrPipelineCallInvalidArgument
	case in.Status != PipelineCallStatusSuccess && in.Status != PipelineCallStatusError:
		return nil, ErrPipelineCallInvalidArgument
	case len(in.ModelKey) > pipelineCallModelKeyColumnWidth:
		return nil, ErrPipelineCallInvalidArgument
	case len(in.Endpoint) > pipelineCallEndpointColumnWidth:
		return nil, ErrPipelineCallInvalidArgument
	case in.DocumentID < 0 || in.InputTokens < 0 || in.OutputTokens < 0 || in.DurationMS < 0:
		return nil, ErrPipelineCallInvalidArgument
	case in.DurationMS > int64(^uint32(0)>>1):
		// duration_ms 列是 int4：超列宽的耗时按载体非法拒绝，让异常
		// 输入显式失败而非静默回绕。
		return nil, ErrPipelineCallInvalidArgument
	}
	out := *in
	out.TraceID = TraceIDFromContext(ctx)
	out.SessionID = SessionIDFromContext(ctx)
	if len(out.SessionID) > pipelineCallSessionColumnWidth {
		return nil, ErrPipelineCallInvalidArgument
	}
	out.InputSummary = uc.redactSummary(in.InputSummary)
	out.OutputSummary = uc.redactSummary(in.OutputSummary)
	out.Error = truncatePipelineCallError(uc.redactSummary(in.Error))
	return &out, nil
}

// redactSummary 消费 pipeline_call 类别脱敏并做长度兜底。未登记类别放行
// 原值但保留截断：留痕目的是留证，因脱敏语义未声明而丢弃整行比落一条
// 已截断原文危害更大；已登记输出同样过上限。
func (uc *PipelineCallLogUsecase) redactSummary(value string) string {
	if value == "" {
		return ""
	}
	if uc.registry != nil {
		redacted, _ := uc.registry.Redact(redact.CategoryPipelineCall, value)
		value = redacted
	}
	return truncatePipelineCallSummary(value)
}

// truncatePipelineCallSummary 按 rune 截断到 PipelineCallSummaryMaxRunes（多
// 字节字符不劈开），尾部以标记说明发生了截断，便于留痕侧识别不完整摘要。
func truncatePipelineCallSummary(value string) string {
	if utf8.RuneCountInString(value) <= PipelineCallSummaryMaxRunes {
		return value
	}
	runes := []rune(value)
	return string(runes[:PipelineCallSummaryMaxRunes]) + "...(truncated)"
}

// truncatePipelineCallError 按 rune 截断错误摘要到 error 列宽（512）。
func truncatePipelineCallError(value string) string {
	if utf8.RuneCountInString(value) <= PipelineCallErrorMaxRunes {
		return value
	}
	runes := []rune(value)
	return string(runes[:PipelineCallErrorMaxRunes]) + "...(truncated)"
}

// List 经动态查询协议分页查询管线调用日志（时间倒序缺省排序）。协议
// 合法性由生成代码校验，非法映射为 ErrPipelineCallInvalidArgument；租户边界
// 由 IdentityTx 注入的会话变量与表 RLS 承担。
func (uc *PipelineCallLogUsecase) List(ctx context.Context, auth Identity, q *dynq.Query) (*PipelineCallLogList, error) {
	return uc.repo.List(ctx, auth, q)
}

// 留痕的 ctx 事实载体：场景与作用文档在调用现场（biz 用例）声明后经 ctx
// 传入能力目录的观察面——场景由最了解调用语义的调用方声明。空白/零值
// 不注入（缺失如实留空，不伪造）。

type pipelineCallSceneKey struct{}

// WithPipelineCallScene 声明本次调用的场景（PipelineCallScenario* 常量）。
// 调用方在发起管线调用前注入；能力目录的观察面消费，缺失按该目录声明
// 的缺省回落。
func WithPipelineCallScene(ctx context.Context, scenario string) context.Context {
	if strings.TrimSpace(scenario) == "" {
		return ctx
	}
	return context.WithValue(ctx, pipelineCallSceneKey{}, scenario)
}

// PipelineCallSceneFromContext 读取调用场景事实；缺失返回空串（由消费能力
// 目录决定缺省回落，docparse 缺失放弃该行）。
func PipelineCallSceneFromContext(ctx context.Context) string {
	s, _ := ctx.Value(pipelineCallSceneKey{}).(string)
	return s
}

type pipelineCallDocumentKey struct{}

// WithPipelineCallDocument 注入本次调用作用的知识条目 ID（kb_document.id）。
// 摄取与解析链路在调用现场注入；检索查询向量化等无文档事实的调用不注入。
func WithPipelineCallDocument(ctx context.Context, documentID int64) context.Context {
	if documentID <= 0 {
		return ctx
	}
	return context.WithValue(ctx, pipelineCallDocumentKey{}, documentID)
}

// PipelineCallDocumentFromContext 读取作用文档事实；缺失返回 0（落库 NULL，
// 不伪造文档归属）。
func PipelineCallDocumentFromContext(ctx context.Context) int64 {
	id, _ := ctx.Value(pipelineCallDocumentKey{}).(int64)
	return id
}
