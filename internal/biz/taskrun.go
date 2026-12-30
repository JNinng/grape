package biz

import (
	"context"
	"encoding/json"
	"time"

	kratoserrors "github.com/go-kratos/kratos/v3/errors"
)

// 子 agent 任务运行（taskrun）与回送锚点的错误语义：
//   - ErrTaskRunInvalidArgument：入参非法（空 id / 空父会话 / 身份缺失、
//     锚点状态非终态等）；
//   - ErrTaskRunNotFound：任务记录的统一 NotFound 哨兵——跨租户/跨用户的
//     记录与不存在的记录一律同形对待，不泄露存在性。本域原语不设按 id
//     点查：不可见的认领/回退表达为 false、不可见的列表表达为空集，调用
//     方无法区分「不存在」与「不可见」；存储错误映射与任务管理端点的
//     404 语义统一引用此哨兵。
var (
	ErrTaskRunInvalidArgument = kratoserrors.BadRequest("AGENT_TASK_RUN_INVALID_ARGUMENT", "invalid agent task run argument")
	ErrTaskRunNotFound        = kratoserrors.NotFound("AGENT_TASK_RUN_NOT_FOUND", "agent task run not found")
)

// TaskRunStatus 是任务运行状态（与表 agent.agent_task_run 的 CHECK 词表
// 及框架 Run.Status 取值一致）：queued/running/finalizing/canceling 为
// 在途态，completed/failed/canceled 为终态。
type TaskRunStatus string

// 任务运行七态。
const (
	TaskRunStatusQueued     TaskRunStatus = "queued"
	TaskRunStatusRunning    TaskRunStatus = "running"
	TaskRunStatusFinalizing TaskRunStatus = "finalizing"
	TaskRunStatusCanceling  TaskRunStatus = "canceling"
	TaskRunStatusCompleted  TaskRunStatus = "completed"
	TaskRunStatusFailed     TaskRunStatus = "failed"
	TaskRunStatusCanceled   TaskRunStatus = "canceled"
)

// IsTerminal 报告状态是否终态：completed/failed/canceled。回送锚点落库、
// 带内消费与重派都只发生在终态。
func (s TaskRunStatus) IsTerminal() bool {
	return s == TaskRunStatusCompleted || s == TaskRunStatusFailed || s == TaskRunStatusCanceled
}

// TaskRun 是一次子 agent 任务运行的领域模型，镜像表 agent.agent_task_run
// 全部列（框架 Run 的持久化字段）。TenantID/UserID 是运行归属（数值用户
// ID，非框架 userKey——userKey 编解码只在框架适配层）：框架以整体快照调
// 存储、Save 只收 diff 后的变更行，每行以自身归属构造身份开事务，故归属
// 随行走而非随调用方走。Progress/Metadata 以落库 JSON 形态透传，Metadata
// 携带 branch_key / redispatched_from / timeout_seconds 等约定键（见
// internal/agent 的常量契约）；StartedAt/FinishedAt 为空即未开始/未结束。
// 时间一律 UTC 墙钟（与 agent schema 的无时区 timestamp 口径一致）。
type TaskRun struct {
	ID string
	// TenantID / UserID 是运行归属（Save 的事务身份来源）。
	TenantID string
	UserID   int64
	// ParentSessionID 是发起委派的父会话；ParentAppName / AppName /
	// ChildSessionID / RequestID / AgentName 是运行装配事实。
	ParentSessionID string
	ParentAppName   string
	AppName         string
	ChildSessionID  string
	RequestID       string
	AgentName       string
	// Task 是委派的任务正文。
	Task string
	// Status 是运行状态（TaskRunStatus* 常量）；Summary/Result/Error 是
	// 终态产出（失败任务 Summary 取自 Error，框架口径）。
	Status  TaskRunStatus
	Summary string
	Result  string
	Error   string
	// Progress 是框架上报的过程进度（可空，nil 落 NULL）。
	Progress json.RawMessage
	// Metadata 是框架保留键值（branch_key 等约定键，nil 落空对象）。
	Metadata map[string]string
	// CreatedAt/UpdatedAt 由框架时钟随行携带；StartedAt/FinishedAt 可空。
	CreatedAt  time.Time
	UpdatedAt  time.Time
	StartedAt  *time.Time
	FinishedAt *time.Time
}

// TaskReturn 是任务结果回送锚点（outbox 形态，表 agent.agent_task_return）：
// 任务到达终态时恒落一行，作为「父会话尚未消费该结果」的事实依据。是否
// 投递由消费侧按主线分支 key 集对 BranchKey 判定；ConsumedAt 为空即未
// 消费。DeliveredRunID/DeliveredBranchKey 在认领时落值——空串
// DeliveredRunID 表示带内消费（父运行已直接读到结果，无唤醒运行），非空
// 即唤醒运行的 id，DeliveredBranchKey 为注入时刻的主线叶 key（历史归属
// 判定）。可空字段以指针镜像可空列；身份（TenantID/UserID）随行落库，
// 供 ops 全量扫描后解码归属。
type TaskReturn struct {
	TenantID string
	UserID   int64
	// ParentSessionID / RunID 与归属三元组共同构成锚点主键。
	ParentSessionID string
	RunID           string
	// BranchKey 是任务发起轮的分支 filter key（可见性判定）；空串即无树
	// 会话的存量任务（无分支维度，恒可见）。
	BranchKey string
	// Status 是锚定时的任务终态（只落终态）。
	Status TaskRunStatus
	// ConsumedAt 是消费时刻（nil 即未消费）；DeliveredRunID 空串为带内
	// 消费、非空为唤醒运行 id，DeliveredBranchKey 为注入时刻的主线叶 key。
	ConsumedAt         *time.Time
	DeliveredRunID     *string
	DeliveredBranchKey *string
	// CreatedAt/UpdatedAt 由落库时刻填充（写侧可不带）。
	CreatedAt time.Time
	UpdatedAt time.Time
}

// TaskRunRepo 是任务运行与回送锚点的仓储接口。带 auth 的方法必须在存储
// 层会话门面的租户事务内执行（RLS），且显式携带认证租户 + 归属过滤（RLS
// 关闭场景的应用层兜底）；跨租户/跨用户的行与不存在的行同形——认领/回退
// 返回 false、列表返回空集，不泄露存在性。LoadRuns 与
// ListPendingReturnsAll 是启动期/重启补投的设施维护读，走 ops 直连槽
// （文档化例外，见 permission.md）：不携带身份、不分租户，归属事实在行
// 内，由调用方按行解码。
type TaskRunRepo interface {
	// LoadRuns 全量加载任务运行（框架启动时重建内存表）。
	LoadRuns(ctx context.Context) ([]*TaskRun, error)
	// SaveRuns 逐行 upsert 变更行（框架快照 diff 后的集合，可能混有不同
	// 租户/用户的行）：每行以自身 (TenantID, UserID) 构造身份开事务；同
	// id 已有行但归属不一致时不变更（uuid 主键下不应发生）。时间取行自带
	// 值，保留框架时钟语义。
	SaveRuns(ctx context.Context, runs []*TaskRun) error
	// EnsureReturn 幂等落锚点（同键已存在则跳过）：恒落、不看分支——
	// 跨分支的任务也先落事实，是否投递由消费侧按主线 key 集判定。行内
	// 身份取 auth。
	EnsureReturn(ctx context.Context, auth Identity, ret *TaskReturn) error
	// ClaimReturn 认领即消费：原子置 consumed_at 与 delivered_*，恰好命中
	// 返回 true；已被消费与不存在的行（含跨租户/跨用户）返回 false。
	// deliveredRunID 空串表示带内消费。幂等键 (auth, parentSessionID, runID)。
	ClaimReturn(ctx context.Context, auth Identity, parentSessionID, runID, deliveredRunID, deliveredBranchKey string) (bool, error)
	// ReleaseReturn 唤醒失败回退：只退自己认领且 delivered_run_id 与传入
	// 凭证相等的行，置回未消费并清 delivered_*；退了返回 true，无匹配
	// （他人认领、带内消费或非该唤醒行的认领）返回 false。
	ReleaseReturn(ctx context.Context, auth Identity, parentSessionID, runID, deliveredRunID string) (bool, error)
	// ListPendingReturns 按父会话列未消费锚点（回送器投递扫描）。
	ListPendingReturns(ctx context.Context, auth Identity, parentSessionID string) ([]*TaskReturn, error)
	// ListDeliveredReturns 按父会话列已唤醒投递的锚点（consumed 且
	// delivered_run_id 非空串——带内消费不算投递）：历史归属判定数据源。
	ListDeliveredReturns(ctx context.Context, auth Identity, parentSessionID string) ([]*TaskReturn, error)
	// ListPendingReturnsAll 全量列未消费锚点（重启补投扫描，ops 槽）。
	ListPendingReturnsAll(ctx context.Context) ([]*TaskReturn, error)
}

// TaskRunUsecase 是子 agent 任务运行的薄收口：框架适配层（Store 与回送
// 器）是唯一消费方。入参校验与错误语义在本层收口；可见性/归属边界由仓储
// 按 auth 强制，跨租户/跨用户与不存在同形（见 ErrTaskRunNotFound）。
type TaskRunUsecase struct {
	repo TaskRunRepo
}

// NewTaskRunUsecase 构造子 agent 任务运行用例。
func NewTaskRunUsecase(repo TaskRunRepo) *TaskRunUsecase {
	return &TaskRunUsecase{repo: repo}
}

// LoadRuns 全量加载任务运行（框架启动期调用，无身份、不分租户）。
func (uc *TaskRunUsecase) LoadRuns(ctx context.Context) ([]*TaskRun, error) {
	return uc.repo.LoadRuns(ctx)
}

// SaveRuns 逐行落库变更行：每行必须自带 ID 与归属（TenantID/UserID），
// 缺失即拒绝——框架以 Background ctx 调存储，事务身份只能来自记录自身。
func (uc *TaskRunUsecase) SaveRuns(ctx context.Context, runs []*TaskRun) error {
	for _, run := range runs {
		if run.ID == "" || run.TenantID == "" || run.UserID <= 0 {
			return ErrTaskRunInvalidArgument
		}
	}
	return uc.repo.SaveRuns(ctx, runs)
}

// EnsureReturn 幂等落回送锚点：只落终态（锚点是「任务已终态且父会话尚未
// 消费」的事实）；branchKey 允许空串——无树会话的存量任务无分支维度。
func (uc *TaskRunUsecase) EnsureReturn(ctx context.Context, auth Identity, parentSessionID, runID, branchKey string, status TaskRunStatus) error {
	if auth.TenantID == "" || auth.UserID <= 0 || parentSessionID == "" || runID == "" || !status.IsTerminal() {
		return ErrTaskRunInvalidArgument
	}
	return uc.repo.EnsureReturn(ctx, auth, &TaskReturn{
		TenantID:        auth.TenantID,
		UserID:          auth.UserID,
		ParentSessionID: parentSessionID,
		RunID:           runID,
		BranchKey:       branchKey,
		Status:          status,
	})
}

// ClaimReturn 认领回送锚点（认领即消费）：true=本行认领成功，false=已被
// 消费或不存在的行（含跨租户/跨用户，同形不泄露存在性）。
func (uc *TaskRunUsecase) ClaimReturn(ctx context.Context, auth Identity, parentSessionID, runID, deliveredRunID, deliveredBranchKey string) (bool, error) {
	if auth.TenantID == "" || auth.UserID <= 0 || parentSessionID == "" || runID == "" {
		return false, ErrTaskRunInvalidArgument
	}
	return uc.repo.ClaimReturn(ctx, auth, parentSessionID, runID, deliveredRunID, deliveredBranchKey)
}

// ReleaseReturn 回退本方认领：只退 deliveredRunID 凭证相符的行，退了返回
// true。凭证为空即拒绝——带内消费没有回退语义。
func (uc *TaskRunUsecase) ReleaseReturn(ctx context.Context, auth Identity, parentSessionID, runID, deliveredRunID string) (bool, error) {
	if auth.TenantID == "" || auth.UserID <= 0 || parentSessionID == "" || runID == "" || deliveredRunID == "" {
		return false, ErrTaskRunInvalidArgument
	}
	return uc.repo.ReleaseReturn(ctx, auth, parentSessionID, runID, deliveredRunID)
}

// ListPendingReturns 列父会话的未消费锚点（回送器投递扫描）。
func (uc *TaskRunUsecase) ListPendingReturns(ctx context.Context, auth Identity, parentSessionID string) ([]*TaskReturn, error) {
	if auth.TenantID == "" || auth.UserID <= 0 || parentSessionID == "" {
		return nil, ErrTaskRunInvalidArgument
	}
	return uc.repo.ListPendingReturns(ctx, auth, parentSessionID)
}

// ListDeliveredReturns 列父会话已唤醒投递的锚点（历史归属判定数据源）。
func (uc *TaskRunUsecase) ListDeliveredReturns(ctx context.Context, auth Identity, parentSessionID string) ([]*TaskReturn, error) {
	if auth.TenantID == "" || auth.UserID <= 0 || parentSessionID == "" {
		return nil, ErrTaskRunInvalidArgument
	}
	return uc.repo.ListDeliveredReturns(ctx, auth, parentSessionID)
}

// ListPendingReturnsAll 全量列未消费锚点（重启补投扫描，无身份、不分租户）。
func (uc *TaskRunUsecase) ListPendingReturnsAll(ctx context.Context) ([]*TaskReturn, error) {
	return uc.repo.ListPendingReturnsAll(ctx)
}
