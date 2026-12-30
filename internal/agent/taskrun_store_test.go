package agent

// taskRunStore（taskrun_store.go）直测：假仓储 + biz.NewTaskRunUsecase。
// 覆盖指纹 diff 只写变更行、Load 基线使 normalize 后首次 Save 只写被标
// failed 的行、中断集合的一次性消费、DO↔Run 映射往返（含空值与指针）、
// Save 不修改入参、异常归属行的跳过。

import (
	"context"
	"encoding/json"
	"reflect"
	"sync"
	"testing"
	"time"

	"grape/internal/biz"

	taskrunruntime "trpc.group/trpc-go/trpc-agent-go/agent/taskrun"
)

// taskrunTestTime 是用例的确定性时钟基准（UTC、无单调钟读数）。
var taskrunTestTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// fakeTaskRunRepo 是 TaskRunRepo 假实现：LoadRuns 吐预置行，SaveRuns 记批。
type fakeTaskRunRepo struct {
	mu        sync.Mutex
	load      []*biz.TaskRun
	saved     [][]*biz.TaskRun
	saveCalls int
}

func (r *fakeTaskRunRepo) LoadRuns(context.Context) ([]*biz.TaskRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*biz.TaskRun(nil), r.load...), nil
}

func (r *fakeTaskRunRepo) SaveRuns(_ context.Context, runs []*biz.TaskRun) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.saveCalls++
	r.saved = append(r.saved, append([]*biz.TaskRun(nil), runs...))
	return nil
}

func (r *fakeTaskRunRepo) EnsureReturn(context.Context, biz.Identity, *biz.TaskReturn) error {
	return nil
}

func (r *fakeTaskRunRepo) ClaimReturn(context.Context, biz.Identity, string, string, string, string) (bool, error) {
	return false, nil
}

func (r *fakeTaskRunRepo) ReleaseReturn(context.Context, biz.Identity, string, string, string) (bool, error) {
	return false, nil
}

func (r *fakeTaskRunRepo) ListPendingReturns(context.Context, biz.Identity, string) ([]*biz.TaskReturn, error) {
	return nil, nil
}

func (r *fakeTaskRunRepo) ListDeliveredReturns(context.Context, biz.Identity, string) ([]*biz.TaskReturn, error) {
	return nil, nil
}

func (r *fakeTaskRunRepo) ListPendingReturnsAll(context.Context) ([]*biz.TaskReturn, error) {
	return nil, nil
}

// newTaskRunTestStore 用预置行构造被测存储，返回仓储以便断言。
func newTaskRunTestStore(rows ...*biz.TaskRun) (*taskRunStore, *fakeTaskRunRepo) {
	repo := &fakeTaskRunRepo{load: rows}
	return newTaskRunStore(biz.NewTaskRunUsecase(repo), nil), repo
}

// taskRunRow 构造一条 DO：缺省字段即最简形态，非零字段按需覆盖。
func taskRunRow(id string, status biz.TaskRunStatus) *biz.TaskRun {
	return &biz.TaskRun{
		ID:              id,
		TenantID:        "t-1",
		UserID:          7,
		ParentSessionID: "parent-" + id,
		ParentAppName:   "grape-agent",
		AppName:         "grape-agent",
		ChildSessionID:  "taskrun:" + id,
		RequestID:       "req-" + id,
		AgentName:       "grape-agent",
		Task:            "do things for " + id,
		Status:          status,
		CreatedAt:       taskrunTestTime,
		UpdatedAt:       taskrunTestTime,
	}
}

// mustLoad 执行 Load 并断言无错。
func mustLoad(t *testing.T, s *taskRunStore) []taskrunruntime.Run {
	t.Helper()
	runs, err := s.Load(context.Background())
	if err != nil {
		t.Fatalf("load: want no error, got %v", err)
	}
	return runs
}

// lastSavedBatch 取仓储最近一次 SaveRuns 收到的行。
func lastSavedBatch(t *testing.T, repo *fakeTaskRunRepo) []*biz.TaskRun {
	t.Helper()
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if repo.saveCalls == 0 {
		t.Fatalf("SaveRuns calls = 0, want at least 1")
	}
	return repo.saved[len(repo.saved)-1]
}

func TestTaskRunStoreSave_threeRowsOneChanged_writesOnlyChangedRow(t *testing.T) {
	s, repo := newTaskRunTestStore(taskRunRow("a", biz.TaskRunStatusCompleted),
		taskRunRow("b", biz.TaskRunStatusCompleted), taskRunRow("c", biz.TaskRunStatusCompleted))
	runs := mustLoad(t, s)
	repo.mu.Lock()
	repo.saveCalls = 0
	repo.saved = nil
	repo.mu.Unlock()

	runs[1].Summary = "updated after model run"
	if err := s.Save(context.Background(), runs); err != nil {
		t.Fatalf("save: want no error, got %v", err)
	}

	batch := lastSavedBatch(t, repo)
	if len(batch) != 1 {
		t.Fatalf("saved rows = %d, want exactly 1", len(batch))
	}
	want, err := taskRunToDO(runs[1])
	if err != nil {
		t.Fatalf("map changed run to DO: %v", err)
	}
	if !reflect.DeepEqual(batch[0], want) {
		t.Fatalf("saved row = %+v, want the changed row %+v", batch[0], want)
	}
	if batch[0].Summary != "updated after model run" {
		t.Fatalf("saved summary = %q, want updated after model run", batch[0].Summary)
	}
}

func TestTaskRunStoreSave_identicalSnapshot_skipsRepo(t *testing.T) {
	s, repo := newTaskRunTestStore(taskRunRow("a", biz.TaskRunStatusCompleted))
	runs := mustLoad(t, s)

	if err := s.Save(context.Background(), runs); err != nil {
		t.Fatalf("save: want no error, got %v", err)
	}
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if repo.saveCalls != 0 {
		t.Fatalf("SaveRuns calls = %d, want 0 for an identical snapshot", repo.saveCalls)
	}
}

func TestTaskRunStoreSave_emptySlice_skipsRepo(t *testing.T) {
	s, repo := newTaskRunTestStore()

	if err := s.Save(context.Background(), nil); err != nil {
		t.Fatalf("save empty slice: want no error, got %v", err)
	}
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if repo.saveCalls != 0 {
		t.Fatalf("SaveRuns calls = %d, want 0 for an empty snapshot", repo.saveCalls)
	}
}

func TestTaskRunStoreLoad_thenFirstSave_writesOnlyNormalizedFailedRow(t *testing.T) {
	// 重启语义：加载含一条在途行，框架 normalizeLoadedRuns 把它标 failed
	// 后首次 persist——基线使只有这一行落库，终态行不重写。
	s, repo := newTaskRunTestStore(taskRunRow("done", biz.TaskRunStatusCompleted),
		taskRunRow("stuck", biz.TaskRunStatusRunning))
	runs := mustLoad(t, s)
	repo.mu.Lock()
	repo.saveCalls = 0
	repo.saved = nil
	repo.mu.Unlock()

	for i := range runs {
		if runs[i].ID == "stuck" {
			runs[i].Status = taskrunruntime.StatusFailed
			runs[i].Error = "interrupted by previous runtime restart"
			runs[i].UpdatedAt = taskrunTestTime.Add(time.Minute)
		}
	}
	if err := s.Save(context.Background(), runs); err != nil {
		t.Fatalf("save: want no error, got %v", err)
	}

	batch := lastSavedBatch(t, repo)
	if len(batch) != 1 {
		t.Fatalf("saved rows = %d, want exactly the normalized row", len(batch))
	}
	if batch[0].ID != "stuck" || batch[0].Status != biz.TaskRunStatusFailed {
		t.Fatalf("saved row = (%s, %s), want (stuck, failed)", batch[0].ID, batch[0].Status)
	}
}

func TestTaskRunStoreLoad_nonTerminalRows_collectedOnceThenCleared(t *testing.T) {
	s, _ := newTaskRunTestStore(taskRunRow("r", biz.TaskRunStatusRunning),
		taskRunRow("q", biz.TaskRunStatusQueued), taskRunRow("c", biz.TaskRunStatusCanceled))
	mustLoad(t, s)

	interrupted := s.takeInterrupted()
	if len(interrupted) != 2 {
		t.Fatalf("interrupted runs = %d, want 2", len(interrupted))
	}
	if interrupted[0].ID != "r" || interrupted[1].ID != "q" {
		t.Fatalf("interrupted ids = (%s, %s), want (r, q) in load order", interrupted[0].ID, interrupted[1].ID)
	}
	if again := s.takeInterrupted(); len(again) != 0 {
		t.Fatalf("second take = %v, want empty", again)
	}
}

func TestTaskRunStoreLoad_invalidOwnerRow_skippedAndNeverInterrupted(t *testing.T) {
	bad := taskRunRow("bad", biz.TaskRunStatusRunning)
	bad.TenantID = "" // 编码不出 userKey
	s, _ := newTaskRunTestStore(bad, taskRunRow("good", biz.TaskRunStatusCompleted))

	runs := mustLoad(t, s)
	if len(runs) != 1 || runs[0].ID != "good" {
		t.Fatalf("loaded ids = %v, want only [good]", runIDsOf(runs))
	}
	if left := s.takeInterrupted(); len(left) != 0 {
		t.Fatalf("interrupted after load = %v, want empty (bad row skipped)", runIDsOf(left))
	}
}

func TestTaskRunStoreSave_undecodableOwner_skipsRowWithoutRepoCall(t *testing.T) {
	s, repo := newTaskRunTestStore(taskRunRow("a", biz.TaskRunStatusCompleted))
	runs := mustLoad(t, s)

	bad := taskrunruntime.Run{ // 无法构造的行：框架侧异常归属
		ID: "z", OwnerUserID: "not-a-user-key", Status: taskrunruntime.StatusCompleted,
		CreatedAt: taskrunTestTime, UpdatedAt: taskrunTestTime,
	}
	merged := append(append([]taskrunruntime.Run{}, runs...), bad)
	if err := s.Save(context.Background(), merged); err != nil {
		t.Fatalf("save: want no error, got %v", err)
	}
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if repo.saveCalls != 0 {
		t.Fatalf("SaveRuns calls = %d, want 0 when the only unknown row is undecodable", repo.saveCalls)
	}
}

func TestTaskRunStoreSave_doesNotMutateInputRuns(t *testing.T) {
	row := taskRunRow("a", biz.TaskRunStatusCompleted)
	row.Metadata = map[string]string{taskRunMetadataBranchKey: "k1"}
	row.Progress = json.RawMessage(`{"event_count":3}`)
	started := taskrunTestTime.Add(time.Second)
	row.StartedAt = &started
	s, repo := newTaskRunTestStore(row)
	runs := mustLoad(t, s)
	runs[0].Status = taskrunruntime.StatusFailed

	before := taskRunFingerprintMust(t, runs[0])
	if err := s.Save(context.Background(), runs); err != nil {
		t.Fatalf("save: want no error, got %v", err)
	}
	if after := taskRunFingerprintMust(t, runs[0]); after != before {
		t.Fatal("input run mutated by Save, want the framework clone untouched")
	}
	_ = lastSavedBatch(t, repo) // 确认确实发生了一次写库
}

func TestTaskRunMapping_fullRow_doRunDoRoundTrips(t *testing.T) {
	started := taskrunTestTime.Add(time.Second)
	finished := taskrunTestTime.Add(time.Minute)
	progress, err := json.Marshal(taskrunruntime.Progress{EventCount: 3, ToolCallCount: 1, TotalTokens: 42})
	if err != nil {
		t.Fatalf("marshal progress: %v", err)
	}
	row := taskRunRow("a", biz.TaskRunStatusRunning)
	row.Metadata = map[string]string{
		taskRunMetadataBranchKey:        "grape-agent/q1",
		taskRunMetadataTimeoutSeconds:   "300",
		taskRunMetadataRedispatchedFrom: "run-0",
	}
	row.Progress = progress
	row.StartedAt, row.FinishedAt = &started, &finished

	run, err := taskRunFromDO(row)
	if err != nil {
		t.Fatalf("DO to Run: %v", err)
	}
	back, err := taskRunToDO(run)
	if err != nil {
		t.Fatalf("Run to DO: %v", err)
	}
	if !reflect.DeepEqual(back, row) {
		t.Fatalf("DO→Run→DO round trip = %+v, want the original row %+v", back, row)
	}
	if run.OwnerUserID != "t-1:7" {
		t.Fatalf("owner user key = %q, want t-1:7", run.OwnerUserID)
	}
	if run.Status != taskrunruntime.StatusRunning {
		t.Fatalf("run status = %q, want running", run.Status)
	}
}

func TestTaskRunMapping_nilPointersAndEmptyMetadata_doRunDoRoundTrips(t *testing.T) {
	// 全空形态：Metadata nil、Progress 空、StartedAt/FinishedAt nil——
	// 往返后仍是原形态（Metadata nil ↔ Run 空 map ↔ DO nil）。
	row := taskRunRow("a", biz.TaskRunStatusQueued)

	run, err := taskRunFromDO(row)
	if err != nil {
		t.Fatalf("DO to Run: %v", err)
	}
	if run.Metadata == nil || run.Progress != nil || run.StartedAt != nil || run.FinishedAt != nil {
		t.Fatalf("empty DO mapped = (metadata %v, progress %v, started %v, finished %v), want empty map and nils",
			run.Metadata, run.Progress, run.StartedAt, run.FinishedAt)
	}
	back, err := taskRunToDO(run)
	if err != nil {
		t.Fatalf("Run to DO: %v", err)
	}
	if !reflect.DeepEqual(back, row) {
		t.Fatalf("DO→Run→DO round trip = %+v, want the original row %+v", back, row)
	}
}

func TestTaskRunMapping_nonCanonicalProgress_roundTripsSemantically(t *testing.T) {
	// 非规范化 JSON（显式零字段与空格）：字节序不保证，JSON 语义必须恒等。
	row := taskRunRow("a", biz.TaskRunStatusCompleted)
	row.Progress = json.RawMessage(`{"event_count": 3, "prompt_tokens": 0}`)

	run, err := taskRunFromDO(row)
	if err != nil {
		t.Fatalf("DO to Run: %v", err)
	}
	if run.Progress == nil || run.Progress.EventCount != 3 || run.Progress.PromptTokens != 0 {
		t.Fatalf("progress parsed = %+v, want EventCount=3 PromptTokens=0", run.Progress)
	}
	back, err := taskRunToDO(run)
	if err != nil {
		t.Fatalf("Run to DO: %v", err)
	}
	var got, want taskrunruntime.Progress
	if err := json.Unmarshal(back.Progress, &got); err != nil {
		t.Fatalf("unmarshal round-tripped progress: %v", err)
	}
	if err := json.Unmarshal(row.Progress, &want); err != nil {
		t.Fatalf("unmarshal original progress: %v", err)
	}
	if got != want {
		t.Fatalf("progress semantic round trip = %+v, want %+v", got, want)
	}
}

func TestTaskRunMapping_badOwnerBothWays_returnsError(t *testing.T) {
	row := taskRunRow("a", biz.TaskRunStatusCompleted)
	row.TenantID = "t:1" // 租户含分隔符，编码失败
	if _, err := taskRunFromDO(row); err == nil {
		t.Fatal("DO with separator tenant accepted, want an encode error")
	}
	run := taskrunruntime.Run{ID: "a", OwnerUserID: "not-a-user-key", Status: taskrunruntime.StatusQueued}
	if _, err := taskRunToDO(run); err == nil {
		t.Fatal("Run with undecodable owner accepted, want a decode error")
	}
}

// 以下是断言辅助：指纹与映射的 must 形态。

func taskRunFingerprintMust(t *testing.T, run taskrunruntime.Run) string {
	t.Helper()
	fp, err := taskRunFingerprint(run)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	return fp
}

func taskRunFromDOMust(t *testing.T, row *biz.TaskRun) taskrunruntime.Run {
	t.Helper()
	run, err := taskRunFromDO(row)
	if err != nil {
		t.Fatalf("DO to Run: %v", err)
	}
	return run
}

func runIDsOf(runs []taskrunruntime.Run) []string {
	ids := make([]string, 0, len(runs))
	for _, run := range runs {
		ids = append(ids, run.ID)
	}
	return ids
}
