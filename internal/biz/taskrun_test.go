package biz

import (
	"context"
	"testing"
	"time"
)

// fakeTaskRunRepo 是任务运行仓储替身：按仓储契约在内存中执行（归属过滤、
// 认领原子性、回退凭证匹配），供用例层语义验证。
type fakeTaskRunRepo struct {
	runs    []*TaskRun
	returns []*TaskReturn
}

// fakeClaimTime 是替身内的固定认领时刻（确定性，不取真实时钟）。
var fakeClaimTime = time.Unix(1700000000, 0).UTC()

func (f *fakeTaskRunRepo) LoadRuns(_ context.Context) ([]*TaskRun, error) {
	return f.runs, nil
}

func (f *fakeTaskRunRepo) SaveRuns(_ context.Context, runs []*TaskRun) error {
	for _, run := range runs {
		replaced := false
		for i, existing := range f.runs {
			if existing.ID == run.ID {
				f.runs[i] = run
				replaced = true
				break
			}
		}
		if !replaced {
			f.runs = append(f.runs, run)
		}
	}
	return nil
}

// findReturn 按归属键定位锚点（认证租户 + 属主 + 父会话 + 运行 id）。
func (f *fakeTaskRunRepo) findReturn(auth Identity, parentSessionID, runID string) *TaskReturn {
	for _, ret := range f.returns {
		if ret.TenantID == auth.TenantID && ret.UserID == auth.UserID &&
			ret.ParentSessionID == parentSessionID && ret.RunID == runID {
			return ret
		}
	}
	return nil
}

func (f *fakeTaskRunRepo) EnsureReturn(_ context.Context, auth Identity, ret *TaskReturn) error {
	if f.findReturn(auth, ret.ParentSessionID, ret.RunID) != nil {
		return nil
	}
	f.returns = append(f.returns, ret)
	return nil
}

func (f *fakeTaskRunRepo) ClaimReturn(_ context.Context, auth Identity, parentSessionID, runID, deliveredRunID, deliveredBranchKey string) (bool, error) {
	ret := f.findReturn(auth, parentSessionID, runID)
	if ret == nil || ret.ConsumedAt != nil {
		return false, nil
	}
	delivered := deliveredRunID
	branch := deliveredBranchKey
	ret.ConsumedAt = &fakeClaimTime
	ret.DeliveredRunID = &delivered
	ret.DeliveredBranchKey = &branch
	return true, nil
}

func (f *fakeTaskRunRepo) ReleaseReturn(_ context.Context, auth Identity, parentSessionID, runID, deliveredRunID string) (bool, error) {
	ret := f.findReturn(auth, parentSessionID, runID)
	if ret == nil || ret.ConsumedAt == nil || ret.DeliveredRunID == nil || *ret.DeliveredRunID != deliveredRunID {
		return false, nil
	}
	ret.ConsumedAt = nil
	ret.DeliveredRunID = nil
	ret.DeliveredBranchKey = nil
	return true, nil
}

func (f *fakeTaskRunRepo) ListPendingReturns(_ context.Context, auth Identity, parentSessionID string) ([]*TaskReturn, error) {
	var out []*TaskReturn
	for _, ret := range f.returns {
		if ret.TenantID == auth.TenantID && ret.UserID == auth.UserID &&
			ret.ParentSessionID == parentSessionID && ret.ConsumedAt == nil {
			out = append(out, ret)
		}
	}
	return out, nil
}

func (f *fakeTaskRunRepo) ListDeliveredReturns(_ context.Context, auth Identity, parentSessionID string) ([]*TaskReturn, error) {
	var out []*TaskReturn
	for _, ret := range f.returns {
		if ret.TenantID == auth.TenantID && ret.UserID == auth.UserID &&
			ret.ParentSessionID == parentSessionID && ret.ConsumedAt != nil &&
			ret.DeliveredRunID != nil && *ret.DeliveredRunID != "" {
			out = append(out, ret)
		}
	}
	return out, nil
}

func (f *fakeTaskRunRepo) ListPendingReturnsAll(_ context.Context) ([]*TaskReturn, error) {
	var out []*TaskReturn
	for _, ret := range f.returns {
		if ret.ConsumedAt == nil {
			out = append(out, ret)
		}
	}
	return out, nil
}

// seededReturn 是属主 (t-1, 7) 在 parent-1 上的一条未消费锚点。
func seededReturn() *TaskReturn {
	return &TaskReturn{
		TenantID:        "t-1",
		UserID:          7,
		ParentSessionID: "parent-1",
		RunID:           "run-1",
		BranchKey:       "grape-agent/n1",
		Status:          TaskRunStatusCompleted,
	}
}

func TestTaskRunStatus_is_terminal(t *testing.T) {
	for _, s := range []TaskRunStatus{TaskRunStatusCompleted, TaskRunStatusFailed, TaskRunStatusCanceled} {
		if !s.IsTerminal() {
			t.Fatalf("status %s: want terminal", s)
		}
	}
	for _, s := range []TaskRunStatus{TaskRunStatusQueued, TaskRunStatusRunning, TaskRunStatusFinalizing, TaskRunStatusCanceling} {
		if s.IsTerminal() {
			t.Fatalf("status %s: want non-terminal", s)
		}
	}
}

func TestTaskRunUsecase_claim_pending_anchor_succeeds(t *testing.T) {
	repo := &fakeTaskRunRepo{returns: []*TaskReturn{seededReturn()}}
	uc := NewTaskRunUsecase(repo)
	ok, err := uc.ClaimReturn(context.Background(), Identity{TenantID: "t-1", UserID: 7}, "parent-1", "run-1", "wake-1", "grape-agent/n1")
	if err != nil || !ok {
		t.Fatalf("claim = %t err = %v, want true <nil>", ok, err)
	}
	ret := repo.returns[0]
	if ret.ConsumedAt == nil || ret.DeliveredRunID == nil || *ret.DeliveredRunID != "wake-1" {
		t.Fatalf("claimed anchor = %+v, want consumed with wake run wake-1", ret)
	}
	if ret.DeliveredBranchKey == nil || *ret.DeliveredBranchKey != "grape-agent/n1" {
		t.Fatalf("delivered branch key = %v, want grape-agent/n1", ret.DeliveredBranchKey)
	}
}

func TestTaskRunUsecase_claim_consumed_anchor_returns_false(t *testing.T) {
	repo := &fakeTaskRunRepo{returns: []*TaskReturn{seededReturn()}}
	uc := NewTaskRunUsecase(repo)
	auth := Identity{TenantID: "t-1", UserID: 7}
	ctx := context.Background()
	if ok, _ := uc.ClaimReturn(ctx, auth, "parent-1", "run-1", "wake-1", "k1"); !ok {
		t.Fatal("first claim: want true")
	}
	ok, err := uc.ClaimReturn(ctx, auth, "parent-1", "run-1", "wake-2", "k1")
	if ok || err != nil {
		t.Fatalf("second claim = %t err = %v, want false <nil>", ok, err)
	}
	if *repo.returns[0].DeliveredRunID != "wake-1" {
		t.Fatalf("delivered run id = %s, want wake-1 kept from first claim", *repo.returns[0].DeliveredRunID)
	}
}

func TestTaskRunUsecase_claim_foreign_anchor_behaves_as_missing(t *testing.T) {
	// 锚点属于 (t-1, 7)：跨用户与跨租户的认领与不存在同形（false, nil），
	// 存在性不可枚举，行保持未消费。
	repo := &fakeTaskRunRepo{returns: []*TaskReturn{seededReturn()}}
	uc := NewTaskRunUsecase(repo)
	for _, auth := range []Identity{{TenantID: "t-1", UserID: 8}, {TenantID: "t-2", UserID: 7}} {
		ok, err := uc.ClaimReturn(context.Background(), auth, "parent-1", "run-1", "wake-x", "k")
		if ok || err != nil {
			t.Fatalf("claim as %v = %t err = %v, want false <nil>", auth, ok, err)
		}
	}
	if repo.returns[0].ConsumedAt != nil {
		t.Fatal("anchor must stay pending after foreign claims")
	}
}

func TestTaskRunUsecase_claim_rejects_invalid_arguments(t *testing.T) {
	uc := NewTaskRunUsecase(&fakeTaskRunRepo{})
	auth := Identity{TenantID: "t-1", UserID: 7}
	for _, tc := range []struct {
		name   string
		auth   Identity
		parent string
		runID  string
	}{
		{"empty parent session", auth, "", "run-1"},
		{"empty run id", auth, "parent-1", ""},
		{"missing tenant", Identity{UserID: 7}, "parent-1", "run-1"},
		{"missing user", Identity{TenantID: "t-1"}, "parent-1", "run-1"},
	} {
		if _, err := uc.ClaimReturn(context.Background(), tc.auth, tc.parent, tc.runID, "wake", "k"); err != ErrTaskRunInvalidArgument {
			t.Fatalf("%s: err = %v, want ErrTaskRunInvalidArgument", tc.name, err)
		}
	}
}

func TestTaskRunUsecase_release_return_only_with_matching_claim(t *testing.T) {
	repo := &fakeTaskRunRepo{returns: []*TaskReturn{seededReturn()}}
	uc := NewTaskRunUsecase(repo)
	auth := Identity{TenantID: "t-1", UserID: 7}
	ctx := context.Background()
	if ok, _ := uc.ClaimReturn(ctx, auth, "parent-1", "run-1", "wake-1", "k"); !ok {
		t.Fatal("claim: want true")
	}
	// 凭证不符（他人唤醒 id）不退。
	if ok, err := uc.ReleaseReturn(ctx, auth, "parent-1", "run-1", "wake-2"); ok || err != nil {
		t.Fatalf("release with foreign wake id = %t err = %v, want false <nil>", ok, err)
	}
	if repo.returns[0].ConsumedAt == nil {
		t.Fatal("anchor must stay consumed after mismatched release")
	}
	if ok, err := uc.ReleaseReturn(ctx, auth, "parent-1", "run-1", "wake-1"); !ok || err != nil {
		t.Fatalf("release own claim = %t err = %v, want true <nil>", ok, err)
	}
	ret := repo.returns[0]
	if ret.ConsumedAt != nil || ret.DeliveredRunID != nil || ret.DeliveredBranchKey != nil {
		t.Fatalf("released anchor = %+v, want pending with cleared delivery", ret)
	}
}

func TestTaskRunUsecase_release_return_scoped_to_owner(t *testing.T) {
	// 他人（跨用户）不能退走本方认领：回退以 (auth, run, 凭证) 定位。
	repo := &fakeTaskRunRepo{returns: []*TaskReturn{seededReturn()}}
	uc := NewTaskRunUsecase(repo)
	owner := Identity{TenantID: "t-1", UserID: 7}
	ctx := context.Background()
	if ok, _ := uc.ClaimReturn(ctx, owner, "parent-1", "run-1", "wake-1", "k"); !ok {
		t.Fatal("claim: want true")
	}
	other := Identity{TenantID: "t-1", UserID: 8}
	if ok, err := uc.ReleaseReturn(ctx, other, "parent-1", "run-1", "wake-1"); ok || err != nil {
		t.Fatalf("foreign release = %t err = %v, want false <nil>", ok, err)
	}
	ret := repo.returns[0]
	if ret.ConsumedAt == nil || ret.DeliveredRunID == nil || *ret.DeliveredRunID != "wake-1" {
		t.Fatalf("anchor = %+v, want claim intact after foreign release", ret)
	}
}

func TestTaskRunUsecase_release_return_rejects_empty_credential(t *testing.T) {
	// 空凭证即拒绝：带内消费没有回退语义，不得以空串匹配到带内认领。
	uc := NewTaskRunUsecase(&fakeTaskRunRepo{})
	if ok, err := uc.ReleaseReturn(context.Background(), Identity{TenantID: "t-1", UserID: 7}, "parent-1", "run-1", ""); ok || err != ErrTaskRunInvalidArgument {
		t.Fatalf("release with empty credential = %t err = %v, want false ErrTaskRunInvalidArgument", ok, err)
	}
}

func TestTaskRunUsecase_ensure_return_is_idempotent(t *testing.T) {
	repo := &fakeTaskRunRepo{}
	uc := NewTaskRunUsecase(repo)
	auth := Identity{TenantID: "t-1", UserID: 7}
	ctx := context.Background()
	if err := uc.EnsureReturn(ctx, auth, "parent-1", "run-1", "grape-agent/n1", TaskRunStatusCompleted); err != nil {
		t.Fatalf("first ensure: %v", err)
	}
	// 重复登记幂等跳过：先到的载荷保留。
	if err := uc.EnsureReturn(ctx, auth, "parent-1", "run-1", "grape-agent/n1", TaskRunStatusFailed); err != nil {
		t.Fatalf("duplicate ensure: %v", err)
	}
	if len(repo.returns) != 1 {
		t.Fatalf("anchor rows = %d, want 1", len(repo.returns))
	}
	ret := repo.returns[0]
	if ret.BranchKey != "grape-agent/n1" || ret.Status != TaskRunStatusCompleted || ret.TenantID != "t-1" || ret.UserID != 7 {
		t.Fatalf("anchor = %+v, want first ensure's payload with row identity", ret)
	}
}

func TestTaskRunUsecase_ensure_return_rejects_invalid_arguments(t *testing.T) {
	repo := &fakeTaskRunRepo{}
	uc := NewTaskRunUsecase(repo)
	auth := Identity{TenantID: "t-1", UserID: 7}
	ctx := context.Background()
	if err := uc.EnsureReturn(ctx, auth, "parent-1", "", "k", TaskRunStatusCompleted); err != ErrTaskRunInvalidArgument {
		t.Fatalf("empty run id err = %v, want ErrTaskRunInvalidArgument", err)
	}
	if err := uc.EnsureReturn(ctx, auth, "", "run-1", "k", TaskRunStatusCompleted); err != ErrTaskRunInvalidArgument {
		t.Fatalf("empty parent err = %v, want ErrTaskRunInvalidArgument", err)
	}
	if err := uc.EnsureReturn(ctx, Identity{UserID: 7}, "parent-1", "run-1", "k", TaskRunStatusCompleted); err != ErrTaskRunInvalidArgument {
		t.Fatalf("missing tenant err = %v, want ErrTaskRunInvalidArgument", err)
	}
	if err := uc.EnsureReturn(ctx, Identity{TenantID: "t-1"}, "parent-1", "run-1", "k", TaskRunStatusCompleted); err != ErrTaskRunInvalidArgument {
		t.Fatalf("missing user err = %v, want ErrTaskRunInvalidArgument", err)
	}
	if err := uc.EnsureReturn(ctx, auth, "parent-1", "run-1", "k", TaskRunStatusRunning); err != ErrTaskRunInvalidArgument {
		t.Fatalf("non-terminal status err = %v, want ErrTaskRunInvalidArgument", err)
	}
	if len(repo.returns) != 0 {
		t.Fatal("no anchor may be written when validation fails")
	}
	// 无树会话（branchKey 空串）合法。
	if err := uc.EnsureReturn(ctx, auth, "parent-1", "run-1", "", TaskRunStatusCompleted); err != nil {
		t.Fatalf("empty branch key err = %v, want nil", err)
	}
	if len(repo.returns) != 1 || repo.returns[0].BranchKey != "" {
		t.Fatalf("anchors = %+v, want one anchor with empty branch key", repo.returns)
	}
}

func TestTaskRunUsecase_save_runs_persists_rows_by_own_identity(t *testing.T) {
	repo := &fakeTaskRunRepo{}
	uc := NewTaskRunUsecase(repo)
	runs := []*TaskRun{
		{ID: "run-1", TenantID: "t-1", UserID: 7, Status: TaskRunStatusQueued},
		{ID: "run-2", TenantID: "t-2", UserID: 9, Status: TaskRunStatusRunning},
	}
	if err := uc.SaveRuns(context.Background(), runs); err != nil {
		t.Fatalf("save runs: %v", err)
	}
	if len(repo.runs) != 2 || repo.runs[0].ID != "run-1" || repo.runs[1].TenantID != "t-2" {
		t.Fatalf("saved rows = %+v, want both tenants persisted by row identity", repo.runs)
	}
}

func TestTaskRunUsecase_save_runs_rejects_rows_without_identity(t *testing.T) {
	repo := &fakeTaskRunRepo{}
	uc := NewTaskRunUsecase(repo)
	for _, run := range []*TaskRun{
		{TenantID: "t-1", UserID: 7},
		{ID: "run-1", UserID: 7},
		{ID: "run-1", TenantID: "t-1"},
	} {
		if err := uc.SaveRuns(context.Background(), []*TaskRun{run}); err != ErrTaskRunInvalidArgument {
			t.Fatalf("run %+v: err = %v, want ErrTaskRunInvalidArgument", run, err)
		}
	}
	if len(repo.runs) != 0 {
		t.Fatal("no row may be persisted when validation fails")
	}
}

func TestTaskRunUsecase_load_runs_returns_rows_across_tenants(t *testing.T) {
	// LoadRuns 是 ops 槽设施读：不分租户全量返回（归属由调用方按行解码）。
	repo := &fakeTaskRunRepo{runs: []*TaskRun{
		{ID: "run-1", TenantID: "t-1", UserID: 7},
		{ID: "run-2", TenantID: "t-2", UserID: 9},
	}}
	uc := NewTaskRunUsecase(repo)
	runs, err := uc.LoadRuns(context.Background())
	if err != nil {
		t.Fatalf("load runs: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("runs = %d, want full load across tenants", len(runs))
	}
}

func TestTaskRunUsecase_list_pending_returns_scoped_to_identity(t *testing.T) {
	repo := &fakeTaskRunRepo{returns: []*TaskReturn{seededReturn()}}
	uc := NewTaskRunUsecase(repo)
	ctx := context.Background()
	owner := Identity{TenantID: "t-1", UserID: 7}
	pending, err := uc.ListPendingReturns(ctx, owner, "parent-1")
	if err != nil || len(pending) != 1 || pending[0].RunID != "run-1" {
		t.Fatalf("owner pending = %+v err = %v, want run-1 <nil>", pending, err)
	}
	// 跨用户与跨租户不可见：空集，与无锚点同形。
	for _, auth := range []Identity{{TenantID: "t-1", UserID: 8}, {TenantID: "t-2", UserID: 7}} {
		pending, err := uc.ListPendingReturns(ctx, auth, "parent-1")
		if err != nil || len(pending) != 0 {
			t.Fatalf("foreign pending = %+v err = %v, want empty <nil>", pending, err)
		}
	}
}

func TestTaskRunUsecase_list_delivered_returns_excludes_in_band(t *testing.T) {
	// 带内消费（delivered_run_id 空串）不算唤醒投递：不出现在已投递列表。
	consumed := fakeClaimTime
	inBand := ""
	emptyKey := ""
	delivered := seededReturn()
	delivered.ConsumedAt = &consumed
	delivered.DeliveredRunID = &inBand
	delivered.DeliveredBranchKey = &emptyKey
	wake := "wake-1"
	wakeBranch := "grape-agent/n1"
	waked := seededReturn()
	waked.RunID = "run-2"
	waked.ConsumedAt = &consumed
	waked.DeliveredRunID = &wake
	waked.DeliveredBranchKey = &wakeBranch
	repo := &fakeTaskRunRepo{returns: []*TaskReturn{delivered, waked}}
	uc := NewTaskRunUsecase(repo)
	got, err := uc.ListDeliveredReturns(context.Background(), Identity{TenantID: "t-1", UserID: 7}, "parent-1")
	if err != nil {
		t.Fatalf("list delivered: %v", err)
	}
	if len(got) != 1 || got[0].RunID != "run-2" {
		t.Fatalf("delivered = %+v, want only the wake-delivered run-2", got)
	}
}

func TestTaskRunUsecase_list_pending_returns_all_without_identity(t *testing.T) {
	// 重启补投扫描走 ops 槽：跨租户未消费锚点全量返回，不携带身份。
	pending2 := seededReturn()
	pending2.TenantID = "t-2"
	pending2.UserID = 9
	pending2.ParentSessionID = "parent-2"
	pending2.RunID = "run-2"
	consumed := fakeClaimTime
	consumedRow := seededReturn()
	consumedRow.RunID = "run-0"
	consumedRow.ConsumedAt = &consumed
	repo := &fakeTaskRunRepo{returns: []*TaskReturn{seededReturn(), consumedRow, pending2}}
	uc := NewTaskRunUsecase(repo)
	all, err := uc.ListPendingReturnsAll(context.Background())
	if err != nil {
		t.Fatalf("list pending all: %v", err)
	}
	if len(all) != 2 || all[0].RunID != "run-1" || all[1].RunID != "run-2" {
		t.Fatalf("pending all = %+v, want unconsumed rows across tenants", all)
	}
}
