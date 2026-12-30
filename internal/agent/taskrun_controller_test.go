// branchController（taskrun_controller.go）直测：内层 Controller、
// branchKeySource、resolve、inBandConsumer 与内层工具均为记录型替身，覆
// 盖可见性判定（归属 + 主线分支 key，fail-closed 与查询失败透传）、Spawn
// 注入（身份 RunContext、resolver 链合成、Metadata 三键、超时缺省、预指
// 派与视图回填）、带内消费触发面（Get / Wait 终态触发、Cancel 不触发）、
// 重派构造与 Redispatch 入口、start_task_run 装饰器的声明改造与补参委
// 托。全部同步路径，-race 稳定。

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sync"
	"testing"
	"time"

	"grape/internal/agent/identity"
	"grape/internal/biz"

	framework "trpc.group/trpc-go/trpc-agent-go/agent"
	taskrunruntime "trpc.group/trpc-go/trpc-agent-go/agent/taskrun"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// ctrlTestTenant / ctrlTestUser 是各用例共用的认证身份；userKey 经
// identity.EncodeUserKey 现算，不耦合编码格式。
const (
	ctrlTestTenant   = "t-1"
	ctrlTestThread   = "th-1"
	ctrlTestAppName  = "grape-agent"
	ctrlTestBranchOK = "k1" // 主线上存在的分支 key
)

var (
	ctrlTestAuth    = biz.Identity{TenantID: ctrlTestTenant, UserID: 7}
	ctrlTestOther   = biz.Identity{TenantID: ctrlTestTenant, UserID: 8}
	errCtrlKeysBoom = errors.New("mainline keys query failed")
)

func ctrlTestUserKey(t *testing.T) string {
	t.Helper()
	key, err := identity.EncodeUserKey(ctrlTestAuth.TenantID, ctrlTestAuth.UserID)
	if err != nil {
		t.Fatalf("encode user key: %v", err)
	}
	return key
}

func ctrlTestOtherKey(t *testing.T) string {
	t.Helper()
	key, err := identity.EncodeUserKey(ctrlTestOther.TenantID, ctrlTestOther.UserID)
	if err != nil {
		t.Fatalf("encode other user key: %v", err)
	}
	return key
}

// ctrlFixedTime 是预指派时刻替身（unixnano = 1700000000123456789）。
var ctrlFixedTime = time.Unix(1700000000, 123456789).UTC()

func ctrlTestContext() context.Context {
	return biz.WithIdentity(context.Background(), ctrlTestAuth)
}

// ctrlTestRun 构造一条可被 Get 命中的运行。
func ctrlTestRun(id, ownerKey, branchKey string, status taskrunruntime.Status) taskrunruntime.Run {
	return taskrunruntime.Run{
		ID:              id,
		OwnerUserID:     ownerKey,
		ParentSessionID: ctrlTestThread,
		AppName:         ctrlTestAppName,
		Task:            "do it",
		Status:          status,
		Metadata:        map[string]string{taskRunMetadataBranchKey: branchKey},
	}
}

// ctrlInner 是内层 Controller 替身：runs 是可编程的内存表（Get 取克隆，
// 与框架一致）；Spawn 记录请求并返回 markRunning 之前的视图形态
// （ChildSessionID / RequestID 为空）。
type ctrlInner struct {
	mu        sync.Mutex
	runs      map[string]*taskrunruntime.Run
	spawnReqs []taskrunruntime.SpawnRequest
	spawnErr  error
	listRuns  []taskrunruntime.Run
	listErr   error
	listCalls int
	getCalls  int

	cancelCalls   int
	cancelRun     *taskrunruntime.Run
	cancelChanged bool

	waitRun *taskrunruntime.Run
	waitErr error
}

var _ taskrunruntime.Controller = (*ctrlInner)(nil)

func newCtrlInner() *ctrlInner {
	return &ctrlInner{runs: make(map[string]*taskrunruntime.Run)}
}

func (f *ctrlInner) seed(run taskrunruntime.Run) {
	f.mu.Lock()
	defer f.mu.Unlock()
	stored := run
	f.runs[run.ID] = &stored
}

func (f *ctrlInner) Get(_ context.Context, runID string) (*taskrunruntime.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	run, ok := f.runs[runID]
	if !ok {
		return nil, taskrunruntime.ErrRunNotFound
	}
	out := *run
	return &out, nil
}

func (f *ctrlInner) Spawn(_ context.Context, req taskrunruntime.SpawnRequest) (taskrunruntime.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.spawnReqs = append(f.spawnReqs, req)
	if f.spawnErr != nil {
		return taskrunruntime.Run{}, f.spawnErr
	}
	// 框架视图形态：markRunning 之前，子会话 / 请求 id 未落值。
	return taskrunruntime.Run{
		ID:              req.ID,
		OwnerUserID:     req.OwnerUserID,
		ParentSessionID: req.ParentSessionID,
		ParentAppName:   req.ParentAppName,
		AppName:         req.AppName,
		AgentName:       req.AgentName,
		Task:            req.Task,
		Status:          taskrunruntime.StatusQueued,
		Metadata:        req.Metadata,
	}, nil
}

func (f *ctrlInner) List(_ context.Context, _ taskrunruntime.ListFilter) ([]taskrunruntime.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]taskrunruntime.Run(nil), f.listRuns...), nil
}

func (f *ctrlInner) Cancel(_ context.Context, _ string) (*taskrunruntime.Run, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelCalls++
	return f.cancelRun, f.cancelChanged, nil
}

func (f *ctrlInner) Wait(_ context.Context, _ string) (*taskrunruntime.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.waitRun, f.waitErr
}

func (f *ctrlInner) spawnCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.spawnReqs)
}

func (f *ctrlInner) cancelCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cancelCalls
}

// ctrlBranches 是 branchKeySource 替身：按 threadID 预置 key 集，错误可
// 注入，记录查询顺序。
type ctrlBranches struct {
	mu      sync.Mutex
	keys    map[string]map[string]bool
	keysErr error
	threads []string
}

func (f *ctrlBranches) MainlineFilterKeys(_ context.Context, _ biz.Identity, _ string, threadID string) (map[string]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.threads = append(f.threads, threadID)
	if f.keysErr != nil {
		return nil, f.keysErr
	}
	keys := f.keys[threadID]
	if keys == nil {
		keys = map[string]bool{}
	}
	return keys, nil
}

func (f *ctrlBranches) MainlineFilterKey(context.Context, biz.Identity, string, string) (string, error) {
	return "", nil
}

func (f *ctrlBranches) queryCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.threads)
}

// ctrlResolver 是 resolve 捕获替身：记录每次合成输入，按预设返回选项或
// 错误。
type ctrlResolver struct {
	mu     sync.Mutex
	ctxs   []context.Context
	inputs []*adapter.RunAgentInput
	opts   []framework.RunOption
	err    error
}

func (r *ctrlResolver) resolve(ctx context.Context, input *adapter.RunAgentInput) ([]framework.RunOption, error) {
	r.mu.Lock()
	r.ctxs = append(r.ctxs, ctx)
	r.inputs = append(r.inputs, input)
	opts := append([]framework.RunOption(nil), r.opts...)
	err := r.err
	r.mu.Unlock()
	return opts, err
}

// ctrlReturns 是 inBandConsumer 记录替身。
type ctrlReturns struct {
	mu       sync.Mutex
	consumed []taskrunruntime.Run
	auths    []biz.Identity
}

func (r *ctrlReturns) consumeInBand(_ context.Context, auth biz.Identity, run taskrunruntime.Run) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.consumed = append(r.consumed, run)
	r.auths = append(r.auths, auth)
}

func (r *ctrlReturns) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.consumed)
}

// branchFixture 组装被测控制器与全部替身（id / 时钟注入保证确定性）。
type branchFixture struct {
	inner    *ctrlInner
	branches *ctrlBranches
	resolver *ctrlResolver
	returns  *ctrlReturns
	ctrl     *branchController
}

func newBranchFixture() *branchFixture {
	f := &branchFixture{
		inner:    newCtrlInner(),
		branches: &ctrlBranches{keys: map[string]map[string]bool{}},
		resolver: &ctrlResolver{},
		returns:  &ctrlReturns{},
	}
	f.ctrl = newBranchController(f.inner, f.branches, ctrlTestAppName, f.resolver.resolve,
		300*time.Second, f.returns, slog.New(slog.DiscardHandler))
	seq := 0
	f.ctrl.newID = func() string {
		seq++
		return fmt.Sprintf("new-%d", seq)
	}
	f.ctrl.nowFunc = func() time.Time { return ctrlFixedTime }
	return f
}

// setMainline 预置 threadID 的主线 key 集（nil = 空集，无树形态）。
func (f *branchFixture) setMainline(threadID string, keys ...string) {
	set := make(map[string]bool, len(keys))
	for _, k := range keys {
		set[k] = true
	}
	f.branches.keys[threadID] = set
}

// spawnViaInvocation 构造带调用 filter key 的 Spawn 输入与上下文：分支
// key 取自 Invocation 的 EventFilterKey。
func spawnViaInvocation(t *testing.T, req taskrunruntime.SpawnRequest, branchKey string) (context.Context, taskrunruntime.SpawnRequest) {
	t.Helper()
	inv := framework.NewInvocation(framework.WithInvocationEventFilterKey(branchKey))
	ctx := framework.NewInvocationContext(ctrlTestContext(), inv)
	return ctx, req
}

func TestGet_branchMatched_returnsRun(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	f.inner.seed(ctrlTestRun("run-1", ctrlTestUserKey(t), ctrlTestBranchOK, taskrunruntime.StatusRunning))

	got, err := f.ctrl.Get(ctrlTestContext(), "run-1")

	if err != nil {
		t.Fatalf("Get returned error: %v", err)
	}
	if got == nil || got.ID != "run-1" {
		t.Fatalf("Get = %+v, want run run-1", got)
	}
	if f.returns.count() != 0 {
		t.Fatalf("consumeInBand calls = %d, want 0 (non-terminal run)", f.returns.count())
	}
}

func TestGet_branchOffMainline_returnsNotFound(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, "k2") // 主线上只有 k2
	f.inner.seed(ctrlTestRun("run-1", ctrlTestUserKey(t), ctrlTestBranchOK, taskrunruntime.StatusRunning))

	_, err := f.ctrl.Get(ctrlTestContext(), "run-1")

	if !errors.Is(err, taskrunruntime.ErrRunNotFound) {
		t.Fatalf("error = %v, want ErrRunNotFound", err)
	}
}

func TestGet_noTreeSession_emptyBranchKey_visible(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread) // 空集（无树）
	f.inner.seed(ctrlTestRun("run-1", ctrlTestUserKey(t), "", taskrunruntime.StatusRunning))

	got, err := f.ctrl.Get(ctrlTestContext(), "run-1")

	if err != nil {
		t.Fatalf("Get returned error: %v", err)
	}
	if got == nil || got.ID != "run-1" {
		t.Fatalf("Get = %+v, want run run-1 (no-tree session has no branch dimension)", got)
	}
}

func TestGet_crossUser_returnsNotFound(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	f.inner.seed(ctrlTestRun("run-1", ctrlTestOtherKey(t), ctrlTestBranchOK, taskrunruntime.StatusRunning))

	_, err := f.ctrl.Get(ctrlTestContext(), "run-1")

	if !errors.Is(err, taskrunruntime.ErrRunNotFound) {
		t.Fatalf("error = %v, want ErrRunNotFound (cross-owner must be invisible)", err)
	}
}

func TestGet_missingIdentity_returnsNotFound(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	f.inner.seed(ctrlTestRun("run-1", ctrlTestUserKey(t), ctrlTestBranchOK, taskrunruntime.StatusRunning))

	_, err := f.ctrl.Get(context.Background(), "run-1")

	if !errors.Is(err, taskrunruntime.ErrRunNotFound) {
		t.Fatalf("error = %v, want ErrRunNotFound (fail-closed without identity)", err)
	}
}

func TestGet_mainlineKeysQueryFailed_returnsQueryError(t *testing.T) {
	f := newBranchFixture()
	f.branches.keysErr = errCtrlKeysBoom
	f.inner.seed(ctrlTestRun("run-1", ctrlTestUserKey(t), ctrlTestBranchOK, taskrunruntime.StatusRunning))

	_, err := f.ctrl.Get(ctrlTestContext(), "run-1")

	if !errors.Is(err, errCtrlKeysBoom) {
		t.Fatalf("error = %v, want query error passthrough", err)
	}
	if errors.Is(err, taskrunruntime.ErrRunNotFound) {
		t.Fatalf("query failure must not be swallowed as ErrRunNotFound")
	}
}

func TestCancel_invisibleRun_returnsNotFoundWithoutCanceling(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	f.inner.seed(ctrlTestRun("run-1", ctrlTestOtherKey(t), ctrlTestBranchOK, taskrunruntime.StatusRunning))

	_, _, err := f.ctrl.Cancel(ctrlTestContext(), "run-1")

	if !errors.Is(err, taskrunruntime.ErrRunNotFound) {
		t.Fatalf("error = %v, want ErrRunNotFound", err)
	}
	if got := f.inner.cancelCount(); got != 0 {
		t.Fatalf("inner cancel calls = %d, want 0 (invisible run must not be canceled)", got)
	}
}

func TestWait_invisibleRun_returnsNotFound(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, "k2")
	f.inner.seed(ctrlTestRun("run-1", ctrlTestUserKey(t), ctrlTestBranchOK, taskrunruntime.StatusRunning))

	_, err := f.ctrl.Wait(ctrlTestContext(), "run-1")

	if !errors.Is(err, taskrunruntime.ErrRunNotFound) {
		t.Fatalf("error = %v, want ErrRunNotFound", err)
	}
}

func TestGet_terminalRun_consumesInBandOnceWithAuth(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	f.inner.seed(ctrlTestRun("run-1", ctrlTestUserKey(t), ctrlTestBranchOK, taskrunruntime.StatusCompleted))

	got, err := f.ctrl.Get(ctrlTestContext(), "run-1")

	if err != nil {
		t.Fatalf("Get returned error: %v", err)
	}
	if got == nil || !got.Status.IsTerminal() {
		t.Fatalf("Get = %+v, want terminal run", got)
	}
	if got := f.returns.count(); got != 1 {
		t.Fatalf("consumeInBand calls = %d, want exactly 1", got)
	}
	if got := f.returns.consumed[0]; got.ID != "run-1" || got.ParentSessionID != ctrlTestThread {
		t.Fatalf("consumed run = %+v, want run-1 on th-1", got)
	}
	if got := f.returns.auths[0]; got != ctrlTestAuth {
		t.Fatalf("consume auth = %+v, want %+v", got, ctrlTestAuth)
	}
}

func TestGet_invisibleRun_doesNotConsume(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, "k2")
	f.inner.seed(ctrlTestRun("run-1", ctrlTestUserKey(t), ctrlTestBranchOK, taskrunruntime.StatusCompleted))

	_, _ = f.ctrl.Get(ctrlTestContext(), "run-1")

	if got := f.returns.count(); got != 0 {
		t.Fatalf("consumeInBand calls = %d, want 0 (invisible run)", got)
	}
}

func TestWait_terminalRun_consumesInBand(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	terminal := ctrlTestRun("run-1", ctrlTestUserKey(t), ctrlTestBranchOK, taskrunruntime.StatusCompleted)
	f.inner.seed(terminal)
	f.inner.waitRun = &terminal

	got, err := f.ctrl.Wait(ctrlTestContext(), "run-1")

	if err != nil {
		t.Fatalf("Wait returned error: %v", err)
	}
	if got == nil || got.Status != taskrunruntime.StatusCompleted {
		t.Fatalf("Wait = %+v, want completed run", got)
	}
	if got := f.returns.count(); got != 1 {
		t.Fatalf("consumeInBand calls = %d, want exactly 1", got)
	}
	if got := f.returns.consumed[0]; got.ID != "run-1" {
		t.Fatalf("consumed run id = %s, want run-1", got.ID)
	}
}

func TestCancel_terminalRun_doesNotConsume(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	terminal := ctrlTestRun("run-1", ctrlTestUserKey(t), ctrlTestBranchOK, taskrunruntime.StatusCanceled)
	f.inner.seed(terminal)
	f.inner.cancelRun = &terminal
	f.inner.cancelChanged = false

	_, _, err := f.ctrl.Cancel(ctrlTestContext(), "run-1")

	if err != nil {
		t.Fatalf("Cancel returned error: %v", err)
	}
	if got := f.returns.count(); got != 0 {
		t.Fatalf("consumeInBand calls = %d, want 0 (cancel never consumes)", got)
	}
}

func TestList_filtersInvisibleAndCrossUserRows(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	f.setMainline("th-2") // 无树会话（空集）
	f.inner.listRuns = []taskrunruntime.Run{
		ctrlTestRun("run-1", ctrlTestUserKey(t), ctrlTestBranchOK, taskrunruntime.StatusCompleted),
		ctrlTestRun("run-2", ctrlTestUserKey(t), "k2", taskrunruntime.StatusCompleted),                                  // 分支不可见
		ctrlTestRun("run-3", ctrlTestOtherKey(t), ctrlTestBranchOK, taskrunruntime.StatusCompleted),                     // 跨用户
		{ID: "run-4", OwnerUserID: ctrlTestUserKey(t), ParentSessionID: "th-2", Status: taskrunruntime.StatusCompleted}, // 无树可见
	}

	got, err := f.ctrl.List(ctrlTestContext(), taskrunruntime.ListFilter{})

	if err != nil {
		t.Fatalf("List returned error: %v", err)
	}
	ids := make([]string, 0, len(got))
	for _, run := range got {
		ids = append(ids, run.ID)
	}
	if !reflect.DeepEqual(ids, []string{"run-1", "run-4"}) {
		t.Fatalf("visible ids = %v, want [run-1 run-4]", ids)
	}
}

func TestList_mainlineKeysQueryFailed_returnsQueryError(t *testing.T) {
	f := newBranchFixture()
	f.branches.keysErr = errCtrlKeysBoom
	f.inner.listRuns = []taskrunruntime.Run{
		ctrlTestRun("run-1", ctrlTestUserKey(t), ctrlTestBranchOK, taskrunruntime.StatusCompleted),
	}

	_, err := f.ctrl.List(ctrlTestContext(), taskrunruntime.ListFilter{})

	if !errors.Is(err, errCtrlKeysBoom) {
		t.Fatalf("error = %v, want query error passthrough", err)
	}
	if errors.Is(err, taskrunruntime.ErrRunNotFound) {
		t.Fatalf("query failure must not be swallowed as ErrRunNotFound")
	}
}

func TestList_missingIdentity_returnsNotFound(t *testing.T) {
	f := newBranchFixture()
	f.inner.listRuns = []taskrunruntime.Run{
		ctrlTestRun("run-1", ctrlTestUserKey(t), ctrlTestBranchOK, taskrunruntime.StatusCompleted),
	}

	_, err := f.ctrl.List(context.Background(), taskrunruntime.ListFilter{})

	if !errors.Is(err, taskrunruntime.ErrRunNotFound) {
		t.Fatalf("error = %v, want ErrRunNotFound (fail-closed without identity)", err)
	}
}

// explicitSpawnReq 是显式分支 key（按钮路径）的请求基形。
func explicitSpawnReq(t *testing.T) taskrunruntime.SpawnRequest {
	t.Helper()
	return taskrunruntime.SpawnRequest{
		OwnerUserID:     ctrlTestUserKey(t),
		ParentSessionID: ctrlTestThread,
		Task:            "hello",
		Metadata:        map[string]string{taskRunMetadataBranchKey: ctrlTestBranchOK},
	}
}

func TestSpawn_metadataExplicitBranch_explicitKeyWinsOverInvocation(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK, "k-from-inv")
	ctx, req := spawnViaInvocation(t, explicitSpawnReq(t), "k-from-inv")

	if _, err := f.ctrl.Spawn(ctx, req); err != nil {
		t.Fatalf("Spawn returned error: %v", err)
	}

	metadata := f.inner.spawnReqs[0].Metadata
	if metadata[taskRunMetadataBranchKey] != ctrlTestBranchOK {
		t.Fatalf("branch_key = %q, want explicit %q to win over invocation key", metadata[taskRunMetadataBranchKey], ctrlTestBranchOK)
	}
}

func TestSpawn_branchKeyFromInvocationFilterKey(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	req := explicitSpawnReq(t)
	req.Metadata = nil // 分支 key 只能来自 Invocation
	ctx, req := spawnViaInvocation(t, req, ctrlTestBranchOK)

	if _, err := f.ctrl.Spawn(ctx, req); err != nil {
		t.Fatalf("Spawn returned error: %v", err)
	}

	metadata := f.inner.spawnReqs[0].Metadata
	if metadata[taskRunMetadataBranchKey] != ctrlTestBranchOK {
		t.Fatalf("branch_key = %q, want %q from invocation filter key", metadata[taskRunMetadataBranchKey], ctrlTestBranchOK)
	}
}

func TestSpawn_noBranchKey_rejectedWithoutSpawn(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread) // 空集：无树会话上无 filter key 可取
	req := explicitSpawnReq(t)
	req.Metadata = nil

	_, err := f.ctrl.Spawn(ctrlTestContext(), req)

	if err == nil {
		t.Fatalf("Spawn must be rejected without any branch key source")
	}
	if got := f.inner.spawnCount(); got != 0 {
		t.Fatalf("inner spawn calls = %d, want 0", got)
	}
}

func TestSpawn_branchKeyInvisible_returnsNotFoundWithoutSpawn(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, "k2")
	req := explicitSpawnReq(t)

	_, err := f.ctrl.Spawn(ctrlTestContext(), req)

	if !errors.Is(err, taskrunruntime.ErrRunNotFound) {
		t.Fatalf("error = %v, want ErrRunNotFound", err)
	}
	if got := f.inner.spawnCount(); got != 0 {
		t.Fatalf("inner spawn calls = %d, want 0", got)
	}
}

func TestSpawn_missingIdentity_rejected(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	req := explicitSpawnReq(t)

	_, err := f.ctrl.Spawn(context.Background(), req)

	if !errors.Is(err, identity.ErrMissingIdentity) {
		t.Fatalf("error = %v, want identity.ErrMissingIdentity", err)
	}
	if got := f.inner.spawnCount(); got != 0 {
		t.Fatalf("inner spawn calls = %d, want 0", got)
	}
}

func TestSpawn_runContext_seedsIdentityIntoChildContext(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)

	if _, err := f.ctrl.Spawn(ctrlTestContext(), explicitSpawnReq(t)); err != nil {
		t.Fatalf("Spawn returned error: %v", err)
	}

	child := f.inner.spawnReqs[0].RunContext(context.Background())
	auth, ok := biz.IdentityFromContext(child)
	if !ok || auth != ctrlTestAuth {
		t.Fatalf("child ctx identity = (%+v, %v), want (%+v, true)", auth, ok, ctrlTestAuth)
	}
}

func TestSpawn_existingRunContext_chainedWithIdentity(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	markerKey := new(int)
	req := explicitSpawnReq(t)
	req.RunContext = func(c context.Context) context.Context {
		return context.WithValue(c, markerKey, "prev")
	}

	if _, err := f.ctrl.Spawn(ctrlTestContext(), req); err != nil {
		t.Fatalf("Spawn returned error: %v", err)
	}

	child := f.inner.spawnReqs[0].RunContext(context.Background())
	if got := child.Value(markerKey); got != "prev" {
		t.Fatalf("marker value = %v, want prev (caller RunContext must be chained)", got)
	}
	if _, ok := biz.IdentityFromContext(child); !ok {
		t.Fatalf("child ctx must also carry identity")
	}
}

func TestChildPropsOfInput_dialogueKeyStripped_originalUntouched(t *testing.T) {
	original := map[string]any{
		dialogueForwardedProp: map[string]any{"nodeId": "q1"},
		"thinking":            "high",
	}

	props := childPropsOfInput(&adapter.RunAgentInput{ForwardedProps: original})

	if _, ok := props["thinking"]; !ok {
		t.Fatalf("props missing thinking key: %v", props)
	}
	if _, ok := props[dialogueForwardedProp]; ok {
		t.Fatalf("props must not carry the dialogue key: %v", props)
	}
	if _, ok := original[dialogueForwardedProp]; !ok {
		t.Fatalf("original forwarded props must stay untouched")
	}
}

func TestChildPropsOfInput_noObjectProps_returnsNil(t *testing.T) {
	if got := childPropsOfInput(nil); got != nil {
		t.Fatalf("props = %v, want nil without input", got)
	}
	if got := childPropsOfInput(&adapter.RunAgentInput{}); got != nil {
		t.Fatalf("props = %v, want nil without forwarded props", got)
	}
	got := childPropsOfInput(&adapter.RunAgentInput{ForwardedProps: map[string]any{dialogueForwardedProp: "x"}})
	if got != nil {
		t.Fatalf("props = %v, want nil when dialogue key is the only entry", got)
	}
}

func TestSpawn_resolverOptions_appendedAfterCallerOptions(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	callerOpt := framework.WithEventFilterKey("caller")
	f.resolver.opts = []framework.RunOption{framework.WithEventFilterKey("resolved")}
	req := explicitSpawnReq(t)
	req.RunOptions = []framework.RunOption{callerOpt}

	if _, err := f.ctrl.Spawn(ctrlTestContext(), req); err != nil {
		t.Fatalf("Spawn returned error: %v", err)
	}

	got := f.inner.spawnReqs[0].RunOptions
	if len(got) != 2 {
		t.Fatalf("run options len = %d, want 2 (caller first, resolver appended)", len(got))
	}
	if reflect.ValueOf(got[0]).Pointer() != reflect.ValueOf(callerOpt).Pointer() {
		t.Fatalf("first option must be the caller-provided one")
	}
	if reflect.ValueOf(got[1]).Pointer() != reflect.ValueOf(f.resolver.opts[0]).Pointer() {
		t.Fatalf("second option must be the resolver-returned one")
	}
}

func TestSpawn_resolverFailed_spawnRejected(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	f.resolver.err = errors.New("resolve failed")
	req := explicitSpawnReq(t)

	_, err := f.ctrl.Spawn(ctrlTestContext(), req)

	if err == nil {
		t.Fatalf("resolver failure must reject the spawn")
	}
	if got := f.inner.spawnCount(); got != 0 {
		t.Fatalf("inner spawn calls = %d, want 0", got)
	}
}

func TestSpawn_noRuntimeProps_resolverInputForwardedPropsNil(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)

	if _, err := f.ctrl.Spawn(ctrlTestContext(), explicitSpawnReq(t)); err != nil {
		t.Fatalf("Spawn returned error: %v", err)
	}

	if len(f.resolver.inputs) != 1 {
		t.Fatalf("resolver inputs = %d, want 1", len(f.resolver.inputs))
	}
	input := f.resolver.inputs[0]
	if input == nil || input.ForwardedProps != nil {
		t.Fatalf("forwarded props = %v, want nil without a runtime run handle", input)
	}
	if input.ThreadID == "" {
		t.Fatalf("resolver input thread id must be the pre-assigned child session id")
	}
	if input.ThreadID != f.inner.spawnReqs[0].ChildSessionID {
		t.Fatalf("resolver thread id = %q, want child session %q", input.ThreadID, f.inner.spawnReqs[0].ChildSessionID)
	}
}

func TestSpawn_view_backfillsChildSessionAndRequestID(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	wantNano := ctrlFixedTime.UnixNano()

	got, err := f.ctrl.Spawn(ctrlTestContext(), explicitSpawnReq(t))

	if err != nil {
		t.Fatalf("Spawn returned error: %v", err)
	}
	if got.ChildSessionID != fmt.Sprintf("taskrun:%s:%d", got.ID, wantNano) {
		t.Fatalf("child session id = %q, want framework shape taskrun:<id>:<unixnano>", got.ChildSessionID)
	}
	if got.RequestID != fmt.Sprintf("taskrun:%s:%d", got.ID, wantNano) {
		t.Fatalf("request id = %q, want framework shape taskrun:<id>:<unixnano>", got.RequestID)
	}
}

func TestSpawn_explicitID_preserved(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	req := explicitSpawnReq(t)
	req.ID = "  my-id  "

	got, err := f.ctrl.Spawn(ctrlTestContext(), req)

	if err != nil {
		t.Fatalf("Spawn returned error: %v", err)
	}
	if got.ID != "my-id" {
		t.Fatalf("run id = %q, want caller id preserved (trimmed)", got.ID)
	}
	if got.ChildSessionID != fmt.Sprintf("taskrun:%s:%d", "my-id", ctrlFixedTime.UnixNano()) {
		t.Fatalf("child session id = %q, want derived from caller id", got.ChildSessionID)
	}
}

func TestSpawn_emptyOwner_filledWithUserKey(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	req := explicitSpawnReq(t)
	req.OwnerUserID = ""

	if _, err := f.ctrl.Spawn(ctrlTestContext(), req); err != nil {
		t.Fatalf("Spawn returned error: %v", err)
	}

	if got := f.inner.spawnReqs[0].OwnerUserID; got != ctrlTestUserKey(t) {
		t.Fatalf("owner = %q, want fallback userKey %q", got, ctrlTestUserKey(t))
	}
}

func TestSpawn_timeoutDefault_fallsBackToRunTimeout(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	req := explicitSpawnReq(t)

	if _, err := f.ctrl.Spawn(ctrlTestContext(), req); err != nil {
		t.Fatalf("Spawn returned error: %v", err)
	}
	if got := f.inner.spawnReqs[0].Timeout; got != 300*time.Second {
		t.Fatalf("timeout = %v, want runTimeout 300s", got)
	}
	if got := f.inner.spawnReqs[0].Metadata[taskRunMetadataTimeoutSeconds]; got != "300" {
		t.Fatalf("timeout_seconds = %q, want 300", got)
	}
}

func TestSpawn_timeoutExplicit_positiveKept(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	req := explicitSpawnReq(t)
	req.Timeout = 5 * time.Second

	if _, err := f.ctrl.Spawn(ctrlTestContext(), req); err != nil {
		t.Fatalf("Spawn returned error: %v", err)
	}

	if got := f.inner.spawnReqs[0].Timeout; got != 5*time.Second {
		t.Fatalf("timeout = %v, want explicit 5s kept", got)
	}
	if got := f.inner.spawnReqs[0].Metadata[taskRunMetadataTimeoutSeconds]; got != "5" {
		t.Fatalf("timeout_seconds = %q, want 5", got)
	}
}

func TestSpawn_metadataThreeKeys_lineageOnlyFromContext(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	ctx := withTaskRunLineage(ctrlTestContext(), "orig-1")

	if _, err := f.ctrl.Spawn(ctx, explicitSpawnReq(t)); err != nil {
		t.Fatalf("Spawn returned error: %v", err)
	}

	metadata := f.inner.spawnReqs[0].Metadata
	if metadata[taskRunMetadataBranchKey] != ctrlTestBranchOK {
		t.Fatalf("branch_key = %q, want %q", metadata[taskRunMetadataBranchKey], ctrlTestBranchOK)
	}
	if metadata[taskRunMetadataTimeoutSeconds] != "300" {
		t.Fatalf("timeout_seconds = %q, want 300", metadata[taskRunMetadataTimeoutSeconds])
	}
	if metadata[taskRunMetadataRedispatchedFrom] != "orig-1" {
		t.Fatalf("redispatched_from = %q, want orig-1 from ctx lineage", metadata[taskRunMetadataRedispatchedFrom])
	}
}

func TestSpawn_metadataExplicitRedispatchedFrom_preserved(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	req := explicitSpawnReq(t)
	req.Metadata[taskRunMetadataRedispatchedFrom] = "explicit-orig"
	ctx := withTaskRunLineage(ctrlTestContext(), "ctx-orig")

	if _, err := f.ctrl.Spawn(ctx, req); err != nil {
		t.Fatalf("Spawn returned error: %v", err)
	}

	if got := f.inner.spawnReqs[0].Metadata[taskRunMetadataRedispatchedFrom]; got != "explicit-orig" {
		t.Fatalf("redispatched_from = %q, want explicit value preserved", got)
	}
}

func TestSpawn_metadataNoLineage_noRedispatchedFrom(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)

	if _, err := f.ctrl.Spawn(ctrlTestContext(), explicitSpawnReq(t)); err != nil {
		t.Fatalf("Spawn returned error: %v", err)
	}

	if got, ok := f.inner.spawnReqs[0].Metadata[taskRunMetadataRedispatchedFrom]; ok {
		t.Fatalf("redispatched_from = %q, want absent without lineage", got)
	}
}

// jsonUnmarshal 是测试内参数解码的小工具（避免直接引 encoding/json 别名）。
func jsonUnmarshal(data []byte, out any) error {
	return json.Unmarshal(data, out)
}

// redispatchOriginal 是重派测试共用的原任务（终态、k1 分支、90s 超时）。
func redispatchOriginal(t *testing.T, status taskrunruntime.Status) taskrunruntime.Run {
	t.Helper()
	run := ctrlTestRun("orig-1", ctrlTestUserKey(t), ctrlTestBranchOK, status)
	run.ParentAppName = "parent-app"
	run.AgentName = "worker"
	run.Metadata[taskRunMetadataTimeoutSeconds] = "90"
	return run
}

func TestRedispatchRequest_reusesFieldsWithTwoMetadataKeys(t *testing.T) {
	f := newBranchFixture()
	original := redispatchOriginal(t, taskrunruntime.StatusCompleted)

	req := f.ctrl.redispatchRequest(original)

	if req.ID != "new-1" {
		t.Fatalf("id = %q, want freshly assigned new-1", req.ID)
	}
	if req.OwnerUserID != original.OwnerUserID ||
		req.ParentSessionID != original.ParentSessionID ||
		req.ParentAppName != original.ParentAppName ||
		req.AppName != original.AppName ||
		req.AgentName != original.AgentName ||
		req.Task != original.Task {
		t.Fatalf("request = %+v, want original facts reused", req)
	}
	if req.Timeout != 90*time.Second {
		t.Fatalf("timeout = %v, want 90s parsed from metadata", req.Timeout)
	}
	if req.ChildSessionID != "" {
		t.Fatalf("child session id = %q, want empty (enrichSpawn re-assigns)", req.ChildSessionID)
	}
	if len(req.RunOptions) != 0 || req.RunContext != nil {
		t.Fatalf("run options / context must be rebuilt by enrichSpawn")
	}
	if len(req.Metadata) != 2 {
		t.Fatalf("metadata keys = %d, want exactly 2", len(req.Metadata))
	}
	if req.Metadata[taskRunMetadataBranchKey] != ctrlTestBranchOK {
		t.Fatalf("branch_key = %q, want %q reused", req.Metadata[taskRunMetadataBranchKey], ctrlTestBranchOK)
	}
	if req.Metadata[taskRunMetadataRedispatchedFrom] != original.ID {
		t.Fatalf("redispatched_from = %q, want %q", req.Metadata[taskRunMetadataRedispatchedFrom], original.ID)
	}
}

func TestRedispatchRequest_timeoutSecondsMissing_zeroTimeout(t *testing.T) {
	f := newBranchFixture()
	original := redispatchOriginal(t, taskrunruntime.StatusCompleted)
	delete(original.Metadata, taskRunMetadataTimeoutSeconds)

	req := f.ctrl.redispatchRequest(original)

	if req.Timeout != 0 {
		t.Fatalf("timeout = %v, want 0 (falls back to runTimeout during enrich)", req.Timeout)
	}
}

func TestRedispatchRequest_timeoutSecondsInvalid_zeroTimeout(t *testing.T) {
	f := newBranchFixture()
	original := redispatchOriginal(t, taskrunruntime.StatusCompleted)
	original.Metadata[taskRunMetadataTimeoutSeconds] = "not-a-number"

	req := f.ctrl.redispatchRequest(original)

	if req.Timeout != 0 {
		t.Fatalf("timeout = %v, want 0 for unparsable metadata", req.Timeout)
	}
}

func TestRedispatch_terminalTask_spawnsDerivedRequest(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	original := redispatchOriginal(t, taskrunruntime.StatusCompleted)
	f.inner.seed(original)

	got, err := f.ctrl.Redispatch(ctrlTestContext(), ctrlTestAuth, "orig-1")

	if err != nil {
		t.Fatalf("Redispatch returned error: %v", err)
	}
	if got := f.inner.spawnCount(); got != 1 {
		t.Fatalf("inner spawn calls = %d, want exactly 1", got)
	}
	req := f.inner.spawnReqs[0]
	if req.Task != original.Task {
		t.Fatalf("task = %q, want %q reused", req.Task, original.Task)
	}
	if req.OwnerUserID != original.OwnerUserID || req.ParentSessionID != original.ParentSessionID {
		t.Fatalf("owner/parent = (%q, %q), want reused", req.OwnerUserID, req.ParentSessionID)
	}
	if req.Metadata[taskRunMetadataRedispatchedFrom] != original.ID {
		t.Fatalf("redispatched_from = %q, want %q", req.Metadata[taskRunMetadataRedispatchedFrom], original.ID)
	}
	if req.Metadata[taskRunMetadataBranchKey] != ctrlTestBranchOK {
		t.Fatalf("branch_key = %q, want %q", req.Metadata[taskRunMetadataBranchKey], ctrlTestBranchOK)
	}
	if req.ChildSessionID == "" || req.RequestID == "" {
		t.Fatalf("child session / request id must be pre-assigned, got (%q, %q)", req.ChildSessionID, req.RequestID)
	}
	if got.ChildSessionID != req.ChildSessionID || got.RequestID != req.RequestID {
		t.Fatalf("returned view not backfilled: (%q, %q)", got.ChildSessionID, got.RequestID)
	}
	// Redispatch 先经 Get：原任务锚点已带内消费。
	if got := f.returns.count(); got != 1 {
		t.Fatalf("consumeInBand calls = %d, want 1 (original anchor consumed)", got)
	}
}

func TestRedispatch_nonTerminalTask_returnsNotFoundWithoutSpawn(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	f.inner.seed(redispatchOriginal(t, taskrunruntime.StatusRunning))

	_, err := f.ctrl.Redispatch(ctrlTestContext(), ctrlTestAuth, "orig-1")

	if !errors.Is(err, taskrunruntime.ErrRunNotFound) {
		t.Fatalf("error = %v, want ErrRunNotFound (non-terminal same shape as missing)", err)
	}
	if got := f.inner.spawnCount(); got != 0 {
		t.Fatalf("inner spawn calls = %d, want 0", got)
	}
}

func TestRedispatch_invisibleTask_returnsNotFound(t *testing.T) {
	f := newBranchFixture()
	f.setMainline(ctrlTestThread, ctrlTestBranchOK)
	other := redispatchOriginal(t, taskrunruntime.StatusCompleted)
	other.OwnerUserID = ctrlTestOtherKey(t)
	f.inner.seed(other)

	_, err := f.ctrl.Redispatch(ctrlTestContext(), ctrlTestAuth, "orig-1")

	if !errors.Is(err, taskrunruntime.ErrRunNotFound) {
		t.Fatalf("error = %v, want ErrRunNotFound", err)
	}
	if got := f.inner.spawnCount(); got != 0 {
		t.Fatalf("inner spawn calls = %d, want 0", got)
	}
}

// ctrlSpawnTool 是装饰器的内层工具替身：记录每次调用的参数字节与 ctx。
type ctrlSpawnTool struct {
	decl   *tool.Declaration
	mu     sync.Mutex
	args   [][]byte
	ctxs   []context.Context
	result any
	err    error
}

func (t *ctrlSpawnTool) Declaration() *tool.Declaration {
	return t.decl
}

func (t *ctrlSpawnTool) Call(ctx context.Context, args []byte) (any, error) {
	t.mu.Lock()
	t.args = append(t.args, append([]byte(nil), args...))
	t.ctxs = append(t.ctxs, ctx)
	result, err := t.result, t.err
	t.mu.Unlock()
	return result, err
}

func (t *ctrlSpawnTool) calls() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.args)
}

func (t *ctrlSpawnTool) lastCall() ([]byte, context.Context) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.args[len(t.args)-1], t.ctxs[len(t.ctxs)-1]
}

// frameworkSpawnDeclaration 构造与框架 start_task_run 同形的声明（task
// 必填，其余可选）。
func frameworkSpawnDeclaration() *tool.Declaration {
	return &tool.Declaration{
		Name:        taskRunToolStart,
		Description: "Start one task run.",
		InputSchema: &tool.Schema{
			Type:     "object",
			Required: []string{"task"},
			Properties: map[string]*tool.Schema{
				"task": {Type: "string"},
			},
		},
	}
}

// toolFixture 组装装饰器与其依赖：内层工具替身 + 真实 branchController
// （可见性走完整规则）+ 已种入的原任务。装饰器按 CallableTool 形状断言
// （构造返回值须同时满足 tool.Tool 与 audit.AuditedTools 的入参形状）。
type toolFixture struct {
	inner     *ctrlSpawnTool
	ctrlInner *ctrlInner
	ctrl      *branchController
	tool      tool.CallableTool
}

func newToolFixture(t *testing.T) *toolFixture {
	t.Helper()
	f := &toolFixture{inner: &ctrlSpawnTool{decl: frameworkSpawnDeclaration()}, ctrlInner: newCtrlInner()}
	branches := &ctrlBranches{keys: map[string]map[string]bool{}}
	set := map[string]bool{ctrlTestBranchOK: true}
	branches.keys[ctrlTestThread] = set
	f.ctrl = newBranchController(f.ctrlInner, branches, ctrlTestAppName, nil, 300*time.Second, nil, slog.New(slog.DiscardHandler))
	seq := 0
	f.ctrl.newID = func() string {
		seq++
		return fmt.Sprintf("new-%d", seq)
	}
	decorated := newRedispatchAwareSpawnTool(f.inner, f.ctrl, slog.New(slog.DiscardHandler))
	callable, ok := decorated.(tool.CallableTool)
	if !ok {
		t.Fatalf("decorator must satisfy tool.CallableTool (audit wrapper shape)")
	}
	f.tool = callable
	f.ctrlInner.seed(redispatchOriginal(t, taskrunruntime.StatusCompleted))
	return f
}

func TestSpawnTool_noRedispatchOf_delegatesArgsByteForByte(t *testing.T) {
	f := newToolFixture(t)
	args := []byte(`{"task":"x","mode":"sync"}`)

	if _, err := f.tool.Call(ctrlTestContext(), args); err != nil {
		t.Fatalf("Call returned error: %v", err)
	}

	if got := f.inner.calls(); got != 1 {
		t.Fatalf("inner calls = %d, want exactly 1", got)
	}
	got, _ := f.inner.lastCall()
	if !bytes.Equal(got, args) {
		t.Fatalf("inner args = %s, want byte-for-byte %s", got, args)
	}
}

func TestSpawnTool_emptyRedispatchOf_delegatesOriginalArgs(t *testing.T) {
	f := newToolFixture(t)
	args := []byte(`{"task":"x","redispatch_of":""}`)

	if _, err := f.tool.Call(ctrlTestContext(), args); err != nil {
		t.Fatalf("Call returned error: %v", err)
	}

	got, _ := f.inner.lastCall()
	if !bytes.Equal(got, args) {
		t.Fatalf("inner args = %s, want original %s (blank redispatch_of is not a redispatch)", got, args)
	}
}

func TestSpawnTool_malformedArgs_delegatesToInner(t *testing.T) {
	f := newToolFixture(t)
	args := []byte(`not-json`)

	if _, err := f.tool.Call(ctrlTestContext(), args); err != nil {
		t.Fatalf("Call returned error: %v", err)
	}

	if got := f.inner.calls(); got != 1 {
		t.Fatalf("inner calls = %d, want 1 (framework reports its own parse error)", got)
	}
}

func TestSpawnTool_redispatchOf_fillsDefaultsAndStripsKey(t *testing.T) {
	f := newToolFixture(t)
	args := []byte(`{"redispatch_of":"orig-1"}`)

	if _, err := f.tool.Call(ctrlTestContext(), args); err != nil {
		t.Fatalf("Call returned error: %v", err)
	}

	got, _ := f.inner.lastCall()
	var in map[string]any
	if err := jsonUnmarshal(got, &in); err != nil {
		t.Fatalf("decode delegated args: %v\n%s", err, got)
	}
	if _, ok := in["redispatch_of"]; ok {
		t.Fatalf("redispatch_of must be stripped before delegation: %v", in)
	}
	if in["task"] != "do it" {
		t.Fatalf("task = %v, want filled from original", in["task"])
	}
	if in["agent_name"] != "worker" {
		t.Fatalf("agent_name = %v, want filled from original", in["agent_name"])
	}
	if in["timeout_seconds"] != float64(90) {
		t.Fatalf("timeout_seconds = %v, want 90 from original metadata", in["timeout_seconds"])
	}
}

func TestSpawnTool_callerValuesPreservedOverOriginal(t *testing.T) {
	f := newToolFixture(t)
	args := []byte(`{"redispatch_of":"orig-1","task":"custom","agent_name":"other","timeout_seconds":7}`)

	if _, err := f.tool.Call(ctrlTestContext(), args); err != nil {
		t.Fatalf("Call returned error: %v", err)
	}

	got, _ := f.inner.lastCall()
	var in map[string]any
	if err := jsonUnmarshal(got, &in); err != nil {
		t.Fatalf("decode delegated args: %v\n%s", err, got)
	}
	if in["task"] != "custom" || in["agent_name"] != "other" || in["timeout_seconds"] != float64(7) {
		t.Fatalf("caller values overwritten: %v", in)
	}
}

func TestSpawnTool_redispatchOf_lineageSeededIntoContext(t *testing.T) {
	f := newToolFixture(t)
	args := []byte(`{"redispatch_of":"orig-1","task":"x"}`)

	if _, err := f.tool.Call(ctrlTestContext(), args); err != nil {
		t.Fatalf("Call returned error: %v", err)
	}

	_, callCtx := f.inner.lastCall()
	if got := taskRunLineageFromContext(callCtx); got != "orig-1" {
		t.Fatalf("lineage = %q, want orig-1", got)
	}
	if _, ok := biz.IdentityFromContext(callCtx); !ok {
		t.Fatalf("identity must survive the lineage injection")
	}
}

func TestSpawnTool_nonTerminalOriginal_rejectedWithoutDelegation(t *testing.T) {
	f := newToolFixture(t)
	running := redispatchOriginal(t, taskrunruntime.StatusRunning)
	f.ctrlInner.seed(running)
	args := []byte(`{"redispatch_of":"orig-1"}`)

	_, err := f.tool.Call(ctrlTestContext(), args)

	if err == nil {
		t.Fatalf("redispatch of a running task must be rejected")
	}
	if errors.Is(err, taskrunruntime.ErrRunNotFound) {
		t.Fatalf("non-terminal rejection must be an explicit error, got not-found shape: %v", err)
	}
	if got := f.inner.calls(); got != 0 {
		t.Fatalf("inner calls = %d, want 0", got)
	}
}

func TestSpawnTool_invisibleOriginal_errorPassthrough(t *testing.T) {
	f := newToolFixture(t)
	other := redispatchOriginal(t, taskrunruntime.StatusCompleted)
	other.OwnerUserID = ctrlTestOtherKey(t)
	f.ctrlInner.seed(other)
	args := []byte(`{"redispatch_of":"orig-1"}`)

	_, err := f.tool.Call(ctrlTestContext(), args)

	if !errors.Is(err, taskrunruntime.ErrRunNotFound) {
		t.Fatalf("error = %v, want ErrRunNotFound passthrough", err)
	}
	if got := f.inner.calls(); got != 0 {
		t.Fatalf("inner calls = %d, want 0", got)
	}
}

func TestSpawnTool_declaration_appendsRedispatchOfWithRequiredUnchanged(t *testing.T) {
	f := newToolFixture(t)

	decl := f.tool.Declaration()

	if decl == nil || decl.Name != taskRunToolStart {
		t.Fatalf("declaration name = %v, want start_task_run passthrough", decl)
	}
	prop := decl.InputSchema.Properties["redispatch_of"]
	if prop == nil || prop.Type != "string" {
		t.Fatalf("redispatch_of property = %+v, want optional string", prop)
	}
	if prop.Description != "Original task id; when set, reuse its task/agent/timeout and record derivation." {
		t.Fatalf("description = %q, want documented redispatch semantics", prop.Description)
	}
	if !reflect.DeepEqual(decl.InputSchema.Required, []string{"task"}) {
		t.Fatalf("required = %v, want unchanged [task]", decl.InputSchema.Required)
	}
}

func TestSpawnTool_declaration_deepCopyKeepsInnerUntouched(t *testing.T) {
	f := newToolFixture(t)

	first := f.tool.Declaration()
	first.InputSchema.Properties["task"].Description = "mutated"
	first.InputSchema.Required = append(first.InputSchema.Required, "extra")

	second := f.tool.Declaration()
	if second.InputSchema.Properties["task"].Description != "" {
		t.Fatalf("inner schema leaked mutation: %q", second.InputSchema.Properties["task"].Description)
	}
	if got := second.InputSchema.Required; len(got) != 1 || got[0] != "task" {
		t.Fatalf("required after mutation = %v, want original [task]", got)
	}
	if _, ok := f.inner.decl.InputSchema.Properties["redispatch_of"]; ok {
		t.Fatalf("inner declaration must not carry the decorator property")
	}
}
