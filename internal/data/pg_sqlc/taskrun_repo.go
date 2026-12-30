package pg_sqlc

// taskRunRepo 是 biz.TaskRunRepo 的 PostgreSQL 实现（agent.agent_task_run
// 任务运行表与 agent.agent_task_return 回送锚点表，子 agent taskrun 域）。
// 带身份的读写经 IdentityTx 在租户事务内执行（RLS），且每条查询显式携带
// 认证租户 + 属主过滤——参数取自认证身份而非请求侧输入，RLS 被关闭时跨
// 租户、跨用户仍不可见（应用层兜底）；upsert 的冲突更新以 excluded 归属
// 一致性为前置条件，同 id 不同归属 0 行不覆盖。
//
// 两个无身份读走 ops 直连槽（LoadRuns 框架启动期重建内存表、
// ListPendingReturnsAll 重启补投扫描）：框架以 Background ctx 调存储，
// 无租户身份可注入，属文档化的设施维护面例外（见 permission.md 第 8 条
// 绕过路径清单）——不分租户全量读，归属事实在行内（tenant_id + user_id
// 随行落库），由调用方按行解码，不构成越权写面。

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"grape/internal/biz"
	"grape/internal/data/pg_sqlc/gen"

	"github.com/jackc/pgx/v5/pgtype"
)

// taskRunRepo 持业务主库句柄（IdentityTx 路径）与运维库句柄（设施维护
// 读路径），两槽互不感知。
type taskRunRepo struct {
	data *Data
	ops  *OpsData
}

// NewTaskRunRepo 构造子 agent 任务运行仓储：业务读写走主库事务门面，
// 启动期/重启补投的两处全量读走 ops 槽。
func NewTaskRunRepo(data *Data, ops *OpsData) biz.TaskRunRepo {
	return &taskRunRepo{data: data, ops: ops}
}

// taskRunTS 渲染 NOT NULL 的 timestamp 参数：统一取 UTC 定位（存储时间
// 口径，见 internal/data/README.md「时间口径」）。
func taskRunTS(t time.Time) pgtype.Timestamp {
	return pgtype.Timestamp{Time: t.UTC(), Valid: true}
}

// taskRunTSPtr 渲染可空 timestamp 参数：nil 即 NULL。
func taskRunTSPtr(t *time.Time) pgtype.Timestamp {
	if t == nil {
		return pgtype.Timestamp{}
	}
	return pgtype.Timestamp{Time: t.UTC(), Valid: true}
}

// taskRunProgressJSON 渲染 progress 载荷：空/nil 落 NULL（无进度），
// 非空以落库字节原样透传（框架产出的 JSON，不做读侧重塑）。
func taskRunProgressJSON(progress json.RawMessage) []byte {
	if len(progress) == 0 {
		return nil
	}
	return []byte(progress)
}

// taskRunMetadataJSON 渲染 metadata 载荷：nil/空落空对象（列 NOT NULL
// 默认 '{}'::jsonb，保持「无键值」形态而非 NULL）。
func taskRunMetadataJSON(metadata map[string]string) []byte {
	if len(metadata) == 0 {
		return []byte("{}")
	}
	raw, err := json.Marshal(metadata)
	if err != nil {
		return []byte("{}")
	}
	return raw
}

// taskRunToBiz 转换为领域模型：可空列 NULL 按指针/空值语义渲染
// （started_at/finished_at NULL 即未开始/未结束）；metadata 为空对象或
// 解析失败按空 map 呈现，其余字段一一对应。
func taskRunToBiz(po *gen.AgentAgentTaskRun) *biz.TaskRun {
	metadata := map[string]string{}
	if len(po.Metadata) > 0 {
		if err := json.Unmarshal(po.Metadata, &metadata); err != nil {
			metadata = map[string]string{}
		}
	}
	return &biz.TaskRun{
		ID:              po.ID,
		TenantID:        po.TenantID,
		UserID:          po.UserID,
		ParentSessionID: po.ParentSessionID,
		ParentAppName:   po.ParentAppName,
		AppName:         po.AppName,
		ChildSessionID:  po.ChildSessionID,
		RequestID:       po.RequestID,
		AgentName:       po.AgentName,
		Task:            po.Task,
		Status:          biz.TaskRunStatus(po.Status),
		Summary:         po.Summary,
		Result:          po.Result,
		Error:           po.Error,
		Progress:        json.RawMessage(po.Progress),
		Metadata:        metadata,
		CreatedAt:       tsToTime(po.CreatedAt),
		UpdatedAt:       tsToTime(po.UpdatedAt),
		StartedAt:       tsToTimePtr(po.StartedAt),
		FinishedAt:      tsToTimePtr(po.FinishedAt),
	}
}

// taskReturnToBiz 转换为领域模型：delivered_* 的 NULL 渲染为 nil、空串
// 渲染为指向空串的指针（带内消费），consumed_at NULL 即未消费。
func taskReturnToBiz(po *gen.AgentAgentTaskReturn) *biz.TaskReturn {
	return &biz.TaskReturn{
		TenantID:           po.TenantID,
		UserID:             po.UserID,
		ParentSessionID:    po.ParentSessionID,
		RunID:              po.RunID,
		BranchKey:          po.BranchKey,
		Status:             biz.TaskRunStatus(po.Status),
		ConsumedAt:         tsToTimePtr(po.ConsumedAt),
		DeliveredRunID:     po.DeliveredRunID,
		DeliveredBranchKey: po.DeliveredBranchKey,
		CreatedAt:          tsToTime(po.CreatedAt),
		UpdatedAt:          tsToTime(po.UpdatedAt),
	}
}

// LoadRuns 全量加载任务运行（框架启动期重建内存表）。经 ops 槽直连
// （grape_ops_u，BYPASSRLS）执行：启动期无租户身份可注入，是不经事务
// 门面的设施维护读例外（permission.md 第 8 条绕过路径清单）；不分租户
// 全量读，归属事实在行内，由适配层按行解码。
func (r *taskRunRepo) LoadRuns(ctx context.Context) ([]*biz.TaskRun, error) {
	rows, err := gen.New(r.ops.db).LoadAgentTaskRuns(ctx)
	if err != nil {
		return nil, fmt.Errorf("pg_sqlc: load agent task runs: %w", err)
	}
	out := make([]*biz.TaskRun, 0, len(rows))
	for i := range rows {
		out = append(out, taskRunToBiz(&rows[i]))
	}
	return out, nil
}

// SaveRuns 逐行 upsert 变更行：每行以自身 (TenantID, UserID) 构造身份开
// 事务（框架以 Background ctx 调存储，身份只能来自记录本身，混合归属的
// 行集合互不套用）；写时间取行自带值并归一 UTC，保留框架时钟语义。
// 同 id 已有行但归属不一致时冲突更新 0 行不变更（uuid 主键下不应发生，
// 防御性兜底，不报错）。
func (r *taskRunRepo) SaveRuns(ctx context.Context, runs []*biz.TaskRun) error {
	if len(runs) == 0 {
		return nil
	}
	for _, run := range runs {
		if run == nil {
			return fmt.Errorf("pg_sqlc: agent task run is nil")
		}
		auth := biz.Identity{TenantID: run.TenantID, UserID: run.UserID}
		if err := r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
			_, err := s.Q().UpsertAgentTaskRun(ctx, gen.UpsertAgentTaskRunParams{
				ID:              run.ID,
				TenantID:        run.TenantID,
				UserID:          run.UserID,
				ParentSessionID: run.ParentSessionID,
				ParentAppName:   run.ParentAppName,
				AppName:         run.AppName,
				ChildSessionID:  run.ChildSessionID,
				RequestID:       run.RequestID,
				AgentName:       run.AgentName,
				Task:            run.Task,
				Status:          string(run.Status),
				Summary:         run.Summary,
				Result:          run.Result,
				Error:           run.Error,
				Progress:        taskRunProgressJSON(run.Progress),
				Metadata:        taskRunMetadataJSON(run.Metadata),
				CreatedAt:       taskRunTS(run.CreatedAt),
				UpdatedAt:       taskRunTS(run.UpdatedAt),
				StartedAt:       taskRunTSPtr(run.StartedAt),
				FinishedAt:      taskRunTSPtr(run.FinishedAt),
			})
			return err
		}); err != nil {
			return fmt.Errorf("pg_sqlc: save agent task run %s: %w", run.ID, err)
		}
	}
	return nil
}

// EnsureReturn 幂等落回送锚点：恒落、不看分支，同主键已存在（重复终态
// 通知）时 DO NOTHING，0 行即已锚定，不报错。
func (r *taskRunRepo) EnsureReturn(ctx context.Context, auth biz.Identity, ret *biz.TaskReturn) error {
	return r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
		_, err := s.Q().EnsureAgentTaskReturn(ctx, gen.EnsureAgentTaskReturnParams{
			TenantID:        auth.TenantID,
			UserID:          auth.UserID,
			ParentSessionID: ret.ParentSessionID,
			RunID:           ret.RunID,
			BranchKey:       ret.BranchKey,
			Status:          string(ret.Status),
		})
		return err
	})
}

// ClaimReturn 认领即消费：原子置 consumed_at 与 delivered_*，恰好命中
// 返回 true；已被消费与不存在的行（含跨租户/跨用户）0 行返回 false，
// 不泄露存在性。deliveredRunID 空串为带内消费——按列空值约定落空串
// （与 DeliveredRunID 读回指向空串的指针对齐，见 queries/agent_taskrun.sql
// 文件头）。
func (r *taskRunRepo) ClaimReturn(ctx context.Context, auth biz.Identity, parentSessionID, runID, deliveredRunID, deliveredBranchKey string) (bool, error) {
	var claimed bool
	err := r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
		rows, err := s.Q().ClaimAgentTaskReturn(ctx, gen.ClaimAgentTaskReturnParams{
			DeliveredRunID:     &deliveredRunID,
			DeliveredBranchKey: &deliveredBranchKey,
			TenantID:           auth.TenantID,
			UserID:             auth.UserID,
			ParentSessionID:    parentSessionID,
			RunID:              runID,
		})
		if err != nil {
			return err
		}
		claimed = rows == 1
		return nil
	})
	if err != nil {
		return false, err
	}
	return claimed, nil
}

// ReleaseReturn 唤醒失败回退：只退自己认领且 delivered_run_id 与传入
// 凭证相等的行，置回未消费并清 delivered_*；退了返回 true，无匹配
// （他人认领、带内消费或非该唤醒行的认领）返回 false。
func (r *taskRunRepo) ReleaseReturn(ctx context.Context, auth biz.Identity, parentSessionID, runID, deliveredRunID string) (bool, error) {
	var released bool
	err := r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
		rows, err := s.Q().ReleaseAgentTaskReturn(ctx, gen.ReleaseAgentTaskReturnParams{
			TenantID:        auth.TenantID,
			UserID:          auth.UserID,
			ParentSessionID: parentSessionID,
			RunID:           runID,
			DeliveredRunID:  &deliveredRunID,
		})
		if err != nil {
			return err
		}
		released = rows == 1
		return nil
	})
	if err != nil {
		return false, err
	}
	return released, nil
}

// ListPendingReturns 按父会话列未消费锚点（回送器投递扫描），升序与
// 锚定顺序对齐。
func (r *taskRunRepo) ListPendingReturns(ctx context.Context, auth biz.Identity, parentSessionID string) ([]*biz.TaskReturn, error) {
	var out []*biz.TaskReturn
	err := r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
		rows, err := s.Q().ListPendingAgentTaskReturns(ctx, gen.ListPendingAgentTaskReturnsParams{
			TenantID:        auth.TenantID,
			UserID:          auth.UserID,
			ParentSessionID: parentSessionID,
		})
		if err != nil {
			return err
		}
		out = make([]*biz.TaskReturn, 0, len(rows))
		for i := range rows {
			out = append(out, taskReturnToBiz(&rows[i]))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListDeliveredReturns 按父会话列已唤醒投递的锚点（历史归属判定数据
// 源）：带内消费（delivered_run_id = ”）不算投递。
func (r *taskRunRepo) ListDeliveredReturns(ctx context.Context, auth biz.Identity, parentSessionID string) ([]*biz.TaskReturn, error) {
	var out []*biz.TaskReturn
	err := r.data.IdentityTx(ctx, pgAuth(auth), func(s *IdentityTx) error {
		rows, err := s.Q().ListDeliveredAgentTaskReturns(ctx, gen.ListDeliveredAgentTaskReturnsParams{
			TenantID:        auth.TenantID,
			UserID:          auth.UserID,
			ParentSessionID: parentSessionID,
		})
		if err != nil {
			return err
		}
		out = make([]*biz.TaskReturn, 0, len(rows))
		for i := range rows {
			out = append(out, taskReturnToBiz(&rows[i]))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListPendingReturnsAll 全量列未消费锚点（重启补投扫描）。经 ops 槽
// 直连（grape_ops_u，BYPASSRLS）执行：重启补投在进程启动期运行，无租户
// 身份可注入，是不经事务门面的设施维护读例外（permission.md 第 8 条绕
// 过路径清单）；不分租户全量读，归属事实在行内，由补投方按行解码后
// 携身份投递。
func (r *taskRunRepo) ListPendingReturnsAll(ctx context.Context) ([]*biz.TaskReturn, error) {
	rows, err := gen.New(r.ops.db).ListPendingAgentTaskReturnsAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("pg_sqlc: list pending agent task returns: %w", err)
	}
	out := make([]*biz.TaskReturn, 0, len(rows))
	for i := range rows {
		out = append(out, taskReturnToBiz(&rows[i]))
	}
	return out, nil
}
