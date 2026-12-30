// taskrun_store.go 是框架 taskrun 运行时（agent/taskrun/inprocess
// Service）的 Store 契约 Postgres 适配：框架 Service 以
// 整体快照调存储（Load 全量 / Save 全量），且 persist 与 Observer 通知用
// context.Background()——身份不能取自 ctx，只能从 Run.OwnerUserID（=
// userKey）自解。本适配做三件事：
//
//   - 框架 Run ↔ biz.TaskRun DO 的显式字段映射（userKey 编解码只在本层）；
//   - Save 的指纹 diff：框架 persist 每次全量克隆快照，指纹 = 整行
//     json.Marshal 的 sha256，只把与上次落库形态不同的行交给仓储 upsert
//     （空 diff 不调仓储，不删除缺失行）；
//   - Load 时记下「加载即非终态」集合（takeInterrupted）：重启后框架
//     normalizeLoadedRuns 把它们静默标 failed，不走 Observer 通知，回送
//     器启动后据此补走同一回送通道。
//
// 归属边界：Save 的每行以自身 (TenantID, UserID) 构造身份，由仓储逐行开
// 租户事务（RLS），见 biz.TaskRunRepo.SaveRuns。

package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"grape/internal/agent/identity"
	"grape/internal/biz"

	taskrunruntime "trpc.group/trpc-go/trpc-agent-go/agent/taskrun"
	taskruninprocess "trpc.group/trpc-go/trpc-agent-go/agent/taskrun/inprocess"
)

// taskRunStore 实现 taskrunruntime.Store：biz 用例之上加指纹 diff 与中断
// 集合。saved 的并发保护自带（框架 persist 侧有 persistMu 串行化，但本类
// 不依赖它）；interrupted 只在 Load 写、takeInterrupted 取，同锁覆盖。
type taskRunStore struct {
	uc     *biz.TaskRunUsecase
	logger *slog.Logger

	mu          sync.Mutex
	saved       map[string]string    // runID → 上次已落库形态的指纹
	interrupted []taskrunruntime.Run // Load 时非终态（重启被标 failed 的候选）
}

var _ taskruninprocess.Store = (*taskRunStore)(nil)

// newTaskRunStore 构造存储适配；logger 为 nil 时回落 slog.Default()。
func newTaskRunStore(uc *biz.TaskRunUsecase, logger *slog.Logger) *taskRunStore {
	if logger == nil {
		logger = slog.Default()
	}
	return &taskRunStore{uc: uc, logger: logger}
}

// Load 全量加载任务运行并重建基线：DO→Run 映射后逐行记指纹（框架启动后
// normalize 的首次 Save 只写被标 failed 的行），非终态行进中断集合。映射
// 失败的行（归属编码不出 userKey）跳过并记 Warn——不入框架内存表，框架
// 不会再保存它。
func (s *taskRunStore) Load(ctx context.Context) ([]taskrunruntime.Run, error) {
	rows, err := s.uc.LoadRuns(ctx)
	if err != nil {
		return nil, fmt.Errorf("agent: load task runs: %w", err)
	}
	runs := make([]taskrunruntime.Run, 0, len(rows))
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saved = make(map[string]string, len(rows))
	s.interrupted = nil
	for _, row := range rows {
		run, err := taskRunFromDO(row)
		if err != nil {
			s.logger.WarnContext(ctx, "agent: skip task run with invalid owner",
				"runId", row.ID, "error", err)
			continue
		}
		fp, err := taskRunFingerprint(run)
		if err != nil {
			return nil, err
		}
		s.saved[run.ID] = fp
		if !run.Status.IsTerminal() {
			s.interrupted = append(s.interrupted, run)
		}
		runs = append(runs, run)
	}
	return runs, nil
}

// Save 落库快照 diff：入参是框架 persist 的克隆体，本方法不修改；只把指
// 纹与基线不同（或基线缺失）的行反向映射后交给仓储。指纹比对在锁内、映
// 射与仓储调用在锁外、指纹更新在成功后锁内——并发调用至多对同一行多写
// 一次（upsert 幂等），不会丢更新。基线缺失的行（含 Load 被跳过的 id）照
// 常写入；归属解码失败的行跳过并记 Warn、不更新指纹（下次 persist 重试，
// 持续可见）。不删除 saved 中入参未含的行。
func (s *taskRunStore) Save(ctx context.Context, runs []taskrunruntime.Run) error {
	type change struct {
		fp  string
		row *biz.TaskRun
	}
	var changed []change
	for _, run := range runs {
		fp, err := taskRunFingerprint(run)
		if err != nil {
			return err
		}
		s.mu.Lock()
		_, seen := s.saved[run.ID]
		unchanged := seen && s.saved[run.ID] == fp
		s.mu.Unlock()
		if unchanged {
			continue
		}
		row, err := taskRunToDO(run)
		if err != nil {
			s.logger.WarnContext(ctx, "agent: skip task run with undecodable owner",
				"runId", run.ID, "error", err)
			continue
		}
		changed = append(changed, change{fp: fp, row: row})
	}
	if len(changed) == 0 {
		return nil
	}
	rows := make([]*biz.TaskRun, len(changed))
	for i, c := range changed {
		rows[i] = c.row
	}
	if err := s.uc.SaveRuns(ctx, rows); err != nil {
		return fmt.Errorf("agent: save task runs: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range changed {
		s.saved[c.row.ID] = c.fp
	}
	return nil
}

// takeInterrupted 取出并清空 Load 时记录的非终态集合（回送器重启补投一
// 次性消费）。
func (s *taskRunStore) takeInterrupted() []taskrunruntime.Run {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.interrupted
	s.interrupted = nil
	return out
}

// taskRunFingerprint 计算 Run 落库形态的指纹：整行 json.Marshal 的 sha256
// 十六进制。Marshal 对 Run 恒成功（字段皆可 JSON 化），失败按防御上抛。
func taskRunFingerprint(run taskrunruntime.Run) (string, error) {
	data, err := json.Marshal(run)
	if err != nil {
		return "", fmt.Errorf("agent: fingerprint task run %s: %w", run.ID, err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// taskRunFromDO 把 biz.TaskRun DO 映射为框架 Run（显式逐字段）。归属编码
// 为 userKey，编码失败（空租户/非正用户）返回错误由调用方跳过该行。时间
// 映射语义：CreatedAt/UpdatedAt 是两侧同形的时间值；StartedAt/FinishedAt
// 两侧同为可空指针，nil ↔ nil、非空深拷贝，值不改动（UTC 化在数据层写侧
// 完成，映射层保留框架时钟语义）。Progress 为 JSON 语义转换：DO 空载荷映
// 射 nil，非空解码为框架 Progress（解码失败按无进度处理——过程字段
// best-effort，不为它拒绝整行）。
func taskRunFromDO(row *biz.TaskRun) (taskrunruntime.Run, error) {
	if row == nil {
		return taskrunruntime.Run{}, fmt.Errorf("agent: nil task run row")
	}
	owner, err := identity.EncodeUserKey(row.TenantID, row.UserID)
	if err != nil {
		return taskrunruntime.Run{}, fmt.Errorf("agent: encode task run owner: %w", err)
	}
	run := taskrunruntime.Run{
		ID:              row.ID,
		OwnerUserID:     owner,
		ParentSessionID: row.ParentSessionID,
		ParentAppName:   row.ParentAppName,
		AppName:         row.AppName,
		ChildSessionID:  row.ChildSessionID,
		RequestID:       row.RequestID,
		AgentName:       row.AgentName,
		Task:            row.Task,
		Status:          taskrunruntime.Status(row.Status),
		Summary:         row.Summary,
		Result:          row.Result,
		Error:           row.Error,
		Metadata:        make(map[string]string, len(row.Metadata)),
		CreatedAt:       row.CreatedAt,
		UpdatedAt:       row.UpdatedAt,
	}
	for key, value := range row.Metadata {
		run.Metadata[key] = value
	}
	if len(row.Progress) > 0 {
		progress := new(taskrunruntime.Progress)
		if err := json.Unmarshal(row.Progress, progress); err == nil {
			run.Progress = progress
		}
	}
	run.StartedAt = cloneTimePtr(row.StartedAt)
	run.FinishedAt = cloneTimePtr(row.FinishedAt)
	return run, nil
}

// taskRunToDO 把框架 Run 映射回 biz.TaskRun DO（taskRunFromDO 的逆）：归
// 属解码失败返回错误由调用方跳过该行。Metadata 空映射为 nil（落库走
// JSONB 缺省 '{}'），非空深拷贝；Progress 为 nil 映射空载荷、非空重新
// marshal（与 fromDO 为 JSON 语义往返，字节序不保证）。时间语义同 fromDO。
func taskRunToDO(run taskrunruntime.Run) (*biz.TaskRun, error) {
	tenant, user, err := identity.DecodeUserKey(run.OwnerUserID)
	if err != nil {
		return nil, fmt.Errorf("agent: decode task run owner: %w", err)
	}
	row := &biz.TaskRun{
		ID:              run.ID,
		TenantID:        tenant,
		UserID:          user,
		ParentSessionID: run.ParentSessionID,
		ParentAppName:   run.ParentAppName,
		AppName:         run.AppName,
		ChildSessionID:  run.ChildSessionID,
		RequestID:       run.RequestID,
		AgentName:       run.AgentName,
		Task:            run.Task,
		Status:          biz.TaskRunStatus(run.Status),
		Summary:         run.Summary,
		Result:          run.Result,
		Error:           run.Error,
		CreatedAt:       run.CreatedAt,
		UpdatedAt:       run.UpdatedAt,
		StartedAt:       cloneTimePtr(run.StartedAt),
		FinishedAt:      cloneTimePtr(run.FinishedAt),
	}
	if len(run.Metadata) > 0 {
		row.Metadata = make(map[string]string, len(run.Metadata))
		for key, value := range run.Metadata {
			row.Metadata[key] = value
		}
	}
	if run.Progress != nil {
		data, err := json.Marshal(run.Progress)
		if err != nil {
			return nil, fmt.Errorf("agent: encode task run progress: %w", err)
		}
		row.Progress = data
	}
	return row, nil
}

// cloneTimePtr 深拷贝可空时间指针（nil 透传），映射两侧互不共享指针。
func cloneTimePtr(v *time.Time) *time.Time {
	if v == nil {
		return nil
	}
	copied := *v
	return &copied
}
