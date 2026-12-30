package pg_sqlc

// 子 agent 任务运行仓储集成测试（真实 PostgreSQL，未设 GRAPE_TEST_ADMIN_DSN /
// GRAPE_TEST_DSN 时跳过）：覆盖 upsert 往返全字段、重复 upsert 只更新字段
// 且 created_at 不变、同 id 跨租户/跨用户不覆盖、锚点归属过滤、并发认领
// 恰好一胜、回退只退自己的认领、带内消费不算投递与 ops 全量读跨租户可见。
// setupTestDB 每例克隆独立库，测试并行互不干扰。

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"grape/internal/biz"
	"grape/internal/data/pg_sqlc/deploy"
)

// taskrunTestAuth 返回 taskrun 测试用身份（RLS 只看租户一致性，用户 ID
// 任意正值即可，不要求 sys_user 有对应行）。
func taskrunTestAuth(tenant string, userID int64) biz.Identity {
	return biz.Identity{TenantID: tenant, UserID: userID}
}

// newTaskRunFixture 构造全字段运行记录：时间取微秒精度的 UTC 时刻
// （无时区 timestamp 列按值自身墙钟写入），FinishedAt 留空验证可空列。
func newTaskRunFixture(id, tenant string, userID int64) *biz.TaskRun {
	created := time.Date(2026, 12, 1, 8, 0, 0, 123456000, time.UTC)
	started := created.Add(time.Second)
	return &biz.TaskRun{
		ID:              id,
		TenantID:        tenant,
		UserID:          userID,
		ParentSessionID: "parent-" + id,
		ParentAppName:   "grape-agent",
		AppName:         "grape-agent",
		ChildSessionID:  "taskrun-" + id,
		RequestID:       "req-" + id,
		AgentName:       "helper",
		Task:            "delegate a sub task",
		Status:          biz.TaskRunStatusRunning,
		Progress:        json.RawMessage(`{"percent":40,"stage":"running"}`),
		Metadata:        map[string]string{"branch_key": "n-0001", "timeout_seconds": "120"},
		CreatedAt:       created,
		UpdatedAt:       created.Add(time.Minute),
		StartedAt:       &started,
	}
}

// newTaskRunRepoForTest 构造绑定当前克隆库的仓储：主库句柄来自 grape_u
// 池，ops 槽复用 grape_ops_u 口令的独立池（LoadRuns /
// ListPendingAgentTaskReturnsAll 走 ops）。
func newTaskRunRepoForTest(t *testing.T) *taskRunRepo {
	t.Helper()
	d := setupTestDB(t)
	ops := setupOpsPool(t, deploy.DatabaseNameFor(t.Name()))
	return NewTaskRunRepo(d, ops).(*taskRunRepo)
}

// TestTaskRunRepo_upsert_roundtrip_loads_all_fields 覆盖主链路：SaveRuns
// 落库后经 ops 槽 LoadRuns 全量读回，全部字段逐一断言（含 Metadata/
// Progress 与四个时间列、UTC 定位、可空 FinishedAt）。
func TestTaskRunRepo_upsert_roundtrip_loads_all_fields(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := newTaskRunRepoForTest(t)
	auth := taskrunTestAuth(dictTenantSeeded, 701)
	run := newTaskRunFixture("roundtrip-1", auth.TenantID, auth.UserID)

	if err := repo.SaveRuns(ctx, []*biz.TaskRun{run}); err != nil {
		t.Fatalf("save runs: %v", err)
	}
	runs, err := repo.LoadRuns(ctx)
	if err != nil {
		t.Fatalf("load runs: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("loaded %d runs, want 1", len(runs))
	}
	got := runs[0]
	if got.ID != run.ID || got.TenantID != run.TenantID || got.UserID != run.UserID {
		t.Fatalf("identity = %s/%s/%d, want %s/%s/%d", got.ID, got.TenantID, got.UserID, run.ID, run.TenantID, run.UserID)
	}
	if got.ParentSessionID != run.ParentSessionID || got.ParentAppName != run.ParentAppName ||
		got.AppName != run.AppName || got.ChildSessionID != run.ChildSessionID ||
		got.RequestID != run.RequestID || got.AgentName != run.AgentName || got.Task != run.Task {
		t.Fatalf("assembly facts = %+v, want %+v", got, run)
	}
	if got.Status != biz.TaskRunStatusRunning || got.Summary != "" || got.Result != "" || got.Error != "" {
		t.Fatalf("status fields = %s/%q/%q/%q, want running with empty summary/result/error",
			got.Status, got.Summary, got.Result, got.Error)
	}
	// jsonb 不保留键序与空白，按解码后的 JSON 值比较。
	var gotProgress, wantProgress any
	if err := json.Unmarshal(got.Progress, &gotProgress); err != nil {
		t.Fatalf("decode loaded progress %s: %v", got.Progress, err)
	}
	if err := json.Unmarshal(run.Progress, &wantProgress); err != nil {
		t.Fatalf("decode fixture progress: %v", err)
	}
	if !reflect.DeepEqual(gotProgress, wantProgress) {
		t.Fatalf("progress = %s, want %s (equal as JSON value)", got.Progress, run.Progress)
	}
	if len(got.Metadata) != 2 || got.Metadata["branch_key"] != "n-0001" || got.Metadata["timeout_seconds"] != "120" {
		t.Fatalf("metadata = %v, want branch_key/timeout_seconds pair", got.Metadata)
	}
	if !got.CreatedAt.Equal(run.CreatedAt) || got.CreatedAt.Location() != time.UTC {
		t.Fatalf("created_at = %v (%v), want %v located in UTC", got.CreatedAt, got.CreatedAt.Location(), run.CreatedAt)
	}
	if !got.UpdatedAt.Equal(run.UpdatedAt) {
		t.Fatalf("updated_at = %v, want %v", got.UpdatedAt, run.UpdatedAt)
	}
	if got.StartedAt == nil || !got.StartedAt.Equal(*run.StartedAt) {
		t.Fatalf("started_at = %v, want %v", got.StartedAt, run.StartedAt)
	}
	if got.FinishedAt != nil {
		t.Fatalf("finished_at = %v, want nil (not finished)", got.FinishedAt)
	}
}

// TestTaskRunRepo_repeat_upsert_updates_row_and_keeps_created_at：同 id
// 再落一版终态行，可变字段更新、created_at 保留原值（框架时钟语义）。
func TestTaskRunRepo_repeat_upsert_updates_row_and_keeps_created_at(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := newTaskRunRepoForTest(t)
	auth := taskrunTestAuth(dictTenantSeeded, 701)
	first := newTaskRunFixture("repeat-1", auth.TenantID, auth.UserID)
	if err := repo.SaveRuns(ctx, []*biz.TaskRun{first}); err != nil {
		t.Fatalf("save first version: %v", err)
	}

	finished := first.CreatedAt.Add(5 * time.Minute)
	second := newTaskRunFixture("repeat-1", auth.TenantID, auth.UserID)
	second.Status = biz.TaskRunStatusCompleted
	second.Summary = "done"
	second.Result = "42"
	second.Metadata = map[string]string{"branch_key": "n-0001"}
	second.Progress = nil
	second.CreatedAt = first.CreatedAt.Add(time.Hour) // 框架快照带的新值，落库应忽略
	second.UpdatedAt = finished
	second.FinishedAt = &finished
	if err := repo.SaveRuns(ctx, []*biz.TaskRun{second}); err != nil {
		t.Fatalf("save second version: %v", err)
	}

	runs, err := repo.LoadRuns(ctx)
	if err != nil {
		t.Fatalf("load runs: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("loaded %d runs, want 1 (same id)", len(runs))
	}
	got := runs[0]
	if got.Status != biz.TaskRunStatusCompleted || got.Summary != "done" || got.Result != "42" {
		t.Fatalf("status fields = %s/%q/%q, want completed/done/42", got.Status, got.Summary, got.Result)
	}
	if got.Progress != nil {
		t.Fatalf("progress = %s, want nil (cleared by second version)", got.Progress)
	}
	if len(got.Metadata) != 1 || got.Metadata["branch_key"] != "n-0001" {
		t.Fatalf("metadata = %v, want only branch_key", got.Metadata)
	}
	if !got.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("created_at = %v, want original %v preserved on conflict update", got.CreatedAt, first.CreatedAt)
	}
	if !got.UpdatedAt.Equal(finished) {
		t.Fatalf("updated_at = %v, want %v", got.UpdatedAt, finished)
	}
	if got.FinishedAt == nil || !got.FinishedAt.Equal(finished) {
		t.Fatalf("finished_at = %v, want %v", got.FinishedAt, finished)
	}
}

// TestTaskRunRepo_same_id_cross_tenant_upsert_keeps_original：同 id 不同
// 租户 upsert 0 行不覆盖（RLS 与冲突更新归属前置双保险），原行不变。
func TestTaskRunRepo_same_id_cross_tenant_upsert_keeps_original(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := newTaskRunRepoForTest(t)
	auth := taskrunTestAuth(dictTenantSeeded, 701)
	original := newTaskRunFixture("cross-tenant-1", auth.TenantID, auth.UserID)
	if err := repo.SaveRuns(ctx, []*biz.TaskRun{original}); err != nil {
		t.Fatalf("save original: %v", err)
	}

	intruder := newTaskRunFixture("cross-tenant-1", dictTenantEmpty, 999)
	intruder.Status = biz.TaskRunStatusFailed
	if err := repo.SaveRuns(ctx, []*biz.TaskRun{intruder}); err != nil {
		t.Fatalf("save cross-tenant upsert: %v (expect silent no-op)", err)
	}

	runs, err := repo.LoadRuns(ctx)
	if err != nil {
		t.Fatalf("load runs: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("loaded %d runs, want 1", len(runs))
	}
	got := runs[0]
	if got.TenantID != auth.TenantID || got.UserID != auth.UserID || got.Status != biz.TaskRunStatusRunning {
		t.Fatalf("row = %s/%d/%s, want original %s/%d/running unchanged",
			got.TenantID, got.UserID, got.Status, auth.TenantID, auth.UserID)
	}
}

// TestTaskRunRepo_same_tenant_cross_user_upsert_keeps_original：同租户
// 不同用户 upsert 冲突更新 WHERE 不命中 0 行，原行不变。
func TestTaskRunRepo_same_tenant_cross_user_upsert_keeps_original(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := newTaskRunRepoForTest(t)
	auth := taskrunTestAuth(dictTenantSeeded, 701)
	original := newTaskRunFixture("cross-user-1", auth.TenantID, auth.UserID)
	if err := repo.SaveRuns(ctx, []*biz.TaskRun{original}); err != nil {
		t.Fatalf("save original: %v", err)
	}

	other := newTaskRunFixture("cross-user-1", auth.TenantID, auth.UserID+1)
	other.Status = biz.TaskRunStatusCanceled
	if err := repo.SaveRuns(ctx, []*biz.TaskRun{other}); err != nil {
		t.Fatalf("save cross-user upsert: %v (expect silent no-op)", err)
	}

	runs, err := repo.LoadRuns(ctx)
	if err != nil {
		t.Fatalf("load runs: %v", err)
	}
	if len(runs) != 1 || runs[0].UserID != auth.UserID || runs[0].Status != biz.TaskRunStatusRunning {
		t.Fatalf("rows = %+v, want single original row owned by %d still running", runs, auth.UserID)
	}
}

// TestTaskRunRepo_pending_returns_scoped_to_auth_tenant_and_user：锚点
// 幂等落库后，跨租户与跨用户的 ListPendingReturns 均不可见（空集），
// 仅归属本人可见。
func TestTaskRunRepo_pending_returns_scoped_to_auth_tenant_and_user(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := newTaskRunRepoForTest(t)
	auth := taskrunTestAuth(dictTenantSeeded, 701)
	ret := &biz.TaskReturn{
		ParentSessionID: "parent-pending",
		RunID:           "pending-1",
		BranchKey:       "n-0001",
		Status:          biz.TaskRunStatusCompleted,
	}
	if err := repo.EnsureReturn(ctx, auth, ret); err != nil {
		t.Fatalf("ensure return: %v", err)
	}
	// 幂等：同键再落一次仍只有一行。
	if err := repo.EnsureReturn(ctx, auth, ret); err != nil {
		t.Fatalf("ensure return again: %v", err)
	}

	own, err := repo.ListPendingReturns(ctx, auth, "parent-pending")
	if err != nil {
		t.Fatalf("list pending returns: %v", err)
	}
	if len(own) != 1 {
		t.Fatalf("own pending returns = %d, want 1 (idempotent ensure)", len(own))
	}
	if own[0].RunID != "pending-1" || own[0].Status != biz.TaskRunStatusCompleted ||
		own[0].ConsumedAt != nil {
		t.Fatalf("pending return = %+v, want unconsumed completed run pending-1", own[0])
	}

	crossUser := taskrunTestAuth(auth.TenantID, auth.UserID+1)
	seenByCrossUser, err := repo.ListPendingReturns(ctx, crossUser, "parent-pending")
	if err != nil {
		t.Fatalf("list pending returns as cross-user: %v", err)
	}
	if len(seenByCrossUser) != 0 {
		t.Fatalf("cross-user saw %d pending returns, want 0", len(seenByCrossUser))
	}

	crossTenant := taskrunTestAuth(dictTenantEmpty, auth.UserID)
	seenByCrossTenant, err := repo.ListPendingReturns(ctx, crossTenant, "parent-pending")
	if err != nil {
		t.Fatalf("list pending returns as cross-tenant: %v", err)
	}
	if len(seenByCrossTenant) != 0 {
		t.Fatalf("cross-tenant saw %d pending returns, want 0", len(seenByCrossTenant))
	}
}

// TestTaskRunRepo_concurrent_claims_exactly_one_winner：两个 goroutine
// 同时认领同一锚点，恰好一胜（true / false 各一）；不存在锚点的认领
// 返回 false。
func TestTaskRunRepo_concurrent_claims_exactly_one_winner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := newTaskRunRepoForTest(t)
	auth := taskrunTestAuth(dictTenantSeeded, 701)
	if err := repo.EnsureReturn(ctx, auth, &biz.TaskReturn{
		ParentSessionID: "parent-race",
		RunID:           "race-1",
		BranchKey:       "",
		Status:          biz.TaskRunStatusFailed,
	}); err != nil {
		t.Fatalf("ensure return: %v", err)
	}

	const workers = 2
	start := make(chan struct{})
	results := make([]bool, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			claimed, err := repo.ClaimReturn(ctx, auth, "parent-race", "race-1",
				fmt.Sprintf("taskresult-wake-%d", i), "n-leaf")
			if err != nil {
				t.Errorf("claim #%d: %v", i, err)
				return
			}
			results[i] = claimed
		}(i)
	}
	close(start)
	wg.Wait()

	winners := 0
	for i, claimed := range results {
		if claimed {
			winners++
		} else {
			t.Logf("worker %d lost the claim (expected for exactly one loser)", i)
		}
	}
	if winners != 1 {
		t.Fatalf("concurrent claims won by %d workers, want exactly 1 (results %v)", winners, results)
	}

	if missing, err := repo.ClaimReturn(ctx, auth, "parent-race", "missing-run",
		"taskresult-x", ""); err != nil || missing {
		t.Fatalf("claim on missing anchor = %v, %v; want false, nil", missing, err)
	}

	pending, err := repo.ListPendingReturns(ctx, auth, "parent-race")
	if err != nil {
		t.Fatalf("list pending after race: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("pending returns after claim = %d, want 0 (claim consumes)", len(pending))
	}
}

// TestTaskRunRepo_release_with_wrong_credential_keeps_consumed：回退只退
// 自己认领的——凭证不符 false 且行仍为已消费；凭证相符才真正退回未消费。
func TestTaskRunRepo_release_with_wrong_credential_keeps_consumed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := newTaskRunRepoForTest(t)
	auth := taskrunTestAuth(dictTenantSeeded, 701)
	if err := repo.EnsureReturn(ctx, auth, &biz.TaskReturn{
		ParentSessionID: "parent-release",
		RunID:           "release-1",
		BranchKey:       "n-0001",
		Status:          biz.TaskRunStatusCompleted,
	}); err != nil {
		t.Fatalf("ensure return: %v", err)
	}
	wake := "taskresult-wake-1"
	if claimed, err := repo.ClaimReturn(ctx, auth, "parent-release", "release-1", wake, "n-leaf"); err != nil || !claimed {
		t.Fatalf("claim = %v, %v; want true, nil", claimed, err)
	}

	if released, err := repo.ReleaseReturn(ctx, auth, "parent-release", "release-1", "taskresult-other"); err != nil || released {
		t.Fatalf("release with wrong credential = %v, %v; want false, nil", released, err)
	}
	pending, err := repo.ListPendingReturns(ctx, auth, "parent-release")
	if err != nil {
		t.Fatalf("list pending after wrong release: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("pending returns after wrong release = %d, want 0 (row stays consumed)", len(pending))
	}

	if released, err := repo.ReleaseReturn(ctx, auth, "parent-release", "release-1", wake); err != nil || !released {
		t.Fatalf("release with own credential = %v, %v; want true, nil", released, err)
	}
	pending, err = repo.ListPendingReturns(ctx, auth, "parent-release")
	if err != nil {
		t.Fatalf("list pending after release: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending returns after release = %d, want 1 (row restored)", len(pending))
	}
}

// TestTaskRunRepo_delivered_returns_exclude_in_band_consumption：带内消费
// （空串凭证）落空串且不算投递，唤醒投递行才进 ListDeliveredReturns；
// 读回的 *string 语义与列空值约定对齐。
func TestTaskRunRepo_delivered_returns_exclude_in_band_consumption(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := newTaskRunRepoForTest(t)
	auth := taskrunTestAuth(dictTenantSeeded, 701)
	parent := "parent-delivered"
	ensure := func(runID, branchKey string) {
		t.Helper()
		if err := repo.EnsureReturn(ctx, auth, &biz.TaskReturn{
			ParentSessionID: parent,
			RunID:           runID,
			BranchKey:       branchKey,
			Status:          biz.TaskRunStatusCompleted,
		}); err != nil {
			t.Fatalf("ensure return %s: %v", runID, err)
		}
	}
	ensure("delivered-in-band", "n-0001")
	ensure("delivered-wake", "n-0002")

	// 带内消费：空串凭证，读回指向空串的指针。
	if claimed, err := repo.ClaimReturn(ctx, auth, parent, "delivered-in-band", "", ""); err != nil || !claimed {
		t.Fatalf("in-band claim = %v, %v; want true, nil", claimed, err)
	}
	// 唤醒投递：非空运行 id + 注入时刻主线叶 key。
	if claimed, err := repo.ClaimReturn(ctx, auth, parent, "delivered-wake", "taskresult-wake-1", "n-leaf"); err != nil || !claimed {
		t.Fatalf("wake claim = %v, %v; want true, nil", claimed, err)
	}

	pending, err := repo.ListPendingReturns(ctx, auth, parent)
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("pending returns = %d, want 0 (both consumed)", len(pending))
	}

	delivered, err := repo.ListDeliveredReturns(ctx, auth, parent)
	if err != nil {
		t.Fatalf("list delivered: %v", err)
	}
	if len(delivered) != 1 {
		t.Fatalf("delivered returns = %d, want 1 (in-band consumption is not a delivery)", len(delivered))
	}
	got := delivered[0]
	if got.RunID != "delivered-wake" {
		t.Fatalf("delivered run = %s, want delivered-wake", got.RunID)
	}
	if got.DeliveredRunID == nil || *got.DeliveredRunID != "taskresult-wake-1" {
		t.Fatalf("delivered_run_id = %v, want taskresult-wake-1", got.DeliveredRunID)
	}
	if got.DeliveredBranchKey == nil || *got.DeliveredBranchKey != "n-leaf" {
		t.Fatalf("delivered_branch_key = %v, want n-leaf", got.DeliveredBranchKey)
	}
	if got.ConsumedAt == nil {
		t.Fatalf("consumed_at = nil, want claim time")
	}
}

// TestTaskRunRepo_pending_all_reads_rows_of_all_tenants：ops 槽全量读
// 不分租户，能看到多个租户的未消费锚点（归属事实在行内）。
func TestTaskRunRepo_pending_all_reads_rows_of_all_tenants(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := newTaskRunRepoForTest(t)
	tenants := []biz.Identity{
		taskrunTestAuth(dictTenantSeeded, 701),
		taskrunTestAuth(dictTenantEmpty, 702),
		taskrunTestAuth("t-super-01", 703),
	}
	want := map[string]biz.Identity{}
	for i, auth := range tenants {
		runID := fmt.Sprintf("scan-%d", i)
		if err := repo.EnsureReturn(ctx, auth, &biz.TaskReturn{
			ParentSessionID: "parent-scan",
			RunID:           runID,
			BranchKey:       "",
			Status:          biz.TaskRunStatusCompleted,
		}); err != nil {
			t.Fatalf("ensure return %s: %v", runID, err)
		}
		want[runID] = auth
	}

	all, err := repo.ListPendingReturnsAll(ctx)
	if err != nil {
		t.Fatalf("list pending returns all: %v", err)
	}
	got := map[string]biz.Identity{}
	for _, ret := range all {
		if _, ok := want[ret.RunID]; ok {
			got[ret.RunID] = biz.Identity{TenantID: ret.TenantID, UserID: ret.UserID}
		}
	}
	if len(got) != len(want) {
		t.Fatalf("ops scan saw %d of %d seeded anchors (%v), want all rows of all tenants", len(got), len(want), got)
	}
	for runID, auth := range want {
		if seen := got[runID]; seen.TenantID != auth.TenantID || seen.UserID != auth.UserID {
			t.Fatalf("anchor %s carried identity %v, want %v (ownership travels with the row)", runID, seen, auth)
		}
	}
}
