package agent

// returnDeliverer（taskrun_return.go）直测：假 TaskRunRepo 经
// biz.NewTaskRunUsecase 注入，branchKeySource / runTracker（登记表）/
// 框架 Runner / taskrun.Controller 均为替身。覆盖投递形态三分（父在途只
// 推卡片 / 不在途唤醒并消费 / 跨分支只落锚点）、认领与回退、gate 占释、
// 终态通知与带内消费、重启补投与卡片预热、visibleOnMainline 四态。异步
// 路径以带超时的轮询对齐，负断言先等正向信号再取沉淀窗口，-race 稳定。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"grape/internal/biz"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	aguitypes "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	taskrunruntime "trpc.group/trpc-go/trpc-agent-go/agent/taskrun"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	aguirunner "trpc.group/trpc-go/trpc-agent-go/server/agui/runner"
)

const (
	returnTestTenant  = "t-1"
	returnTestThread  = "th-parent"
	returnTestAppName = "grape-agent"
	// returnTestUserKey = identity.EncodeUserKey(returnTestTenant, 7)。
	returnTestUserKey = "t-1:7"
)

var (
	returnTestUserID = int64(7)
	returnTestAuth   = biz.Identity{TenantID: returnTestTenant, UserID: returnTestUserID}
)

// fakeReturnClaim / fakeReturnRelease 是认领与回退的调用记录。
type fakeReturnClaim struct {
	auth      biz.Identity
	threadID  string
	runID     string
	delivered string
	leafKey   string
}

type fakeReturnRelease struct {
	auth      biz.Identity
	threadID  string
	runID     string
	delivered string
}

// fakeReturnRepo 是可编程的 TaskRunRepo 假实现：EnsureReturn 成功即把锚
// 点并入 pending（模拟 outbox 落库后进入未消费集合），claimOK 按 runID
// 强制认领失败（缺省成功）。
type fakeReturnRepo struct {
	mu         sync.Mutex
	load       []*biz.TaskRun
	pending    []*biz.TaskReturn
	pendingAll []*biz.TaskReturn
	delivered  []*biz.TaskReturn
	claimOK    map[string]bool
	ensureErr  error
	listErr    error
	listAllErr error

	ensures          []*biz.TaskReturn
	claims           []fakeReturnClaim
	releases         []fakeReturnRelease
	listPendingCalls int
}

func (r *fakeReturnRepo) LoadRuns(context.Context) ([]*biz.TaskRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*biz.TaskRun(nil), r.load...), nil
}

func (r *fakeReturnRepo) SaveRuns(context.Context, []*biz.TaskRun) error { return nil }

func (r *fakeReturnRepo) EnsureReturn(_ context.Context, auth biz.Identity, ret *biz.TaskReturn) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	row := *ret
	row.TenantID, row.UserID = auth.TenantID, auth.UserID
	r.ensures = append(r.ensures, &row)
	if r.ensureErr != nil {
		return r.ensureErr
	}
	r.pending = append(r.pending, &row)
	return nil
}

func (r *fakeReturnRepo) ClaimReturn(_ context.Context, auth biz.Identity, threadID, runID, deliveredRunID, deliveredBranchKey string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.claims = append(r.claims, fakeReturnClaim{auth, threadID, runID, deliveredRunID, deliveredBranchKey})
	if ok, defined := r.claimOK[runID]; defined {
		return ok, nil
	}
	return true, nil
}

func (r *fakeReturnRepo) ReleaseReturn(_ context.Context, auth biz.Identity, threadID, runID, deliveredRunID string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.releases = append(r.releases, fakeReturnRelease{auth, threadID, runID, deliveredRunID})
	return true, nil
}

func (r *fakeReturnRepo) ListPendingReturns(context.Context, biz.Identity, string) ([]*biz.TaskReturn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listPendingCalls++
	if r.listErr != nil {
		return nil, r.listErr
	}
	return append([]*biz.TaskReturn(nil), r.pending...), nil
}

func (r *fakeReturnRepo) ListDeliveredReturns(context.Context, biz.Identity, string) ([]*biz.TaskReturn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*biz.TaskReturn(nil), r.delivered...), nil
}

func (r *fakeReturnRepo) ListPendingReturnsAll(context.Context) ([]*biz.TaskReturn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.listAllErr != nil {
		return nil, r.listAllErr
	}
	return append([]*biz.TaskReturn(nil), r.pendingAll...), nil
}

func (r *fakeReturnRepo) claimsSnapshot() []fakeReturnClaim {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]fakeReturnClaim(nil), r.claims...)
}

func (r *fakeReturnRepo) releasesSnapshot() []fakeReturnRelease {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]fakeReturnRelease(nil), r.releases...)
}

func (r *fakeReturnRepo) ensuresSnapshot() []*biz.TaskReturn {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*biz.TaskReturn(nil), r.ensures...)
}

func (r *fakeReturnRepo) listPendingCallsCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listPendingCalls
}

func (r *fakeReturnRepo) setPending(rets ...*biz.TaskReturn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pending = rets
}

// fakeBranchSource 是 branchKeySource 替身：keys / leaf 预置，错误可注入。
type fakeBranchSource struct {
	mu        sync.Mutex
	keys      map[string]bool
	keysErr   error
	leaf      string
	leafErr   error
	keysCalls int
	leafCalls int
}

func (f *fakeBranchSource) MainlineFilterKeys(context.Context, biz.Identity, string, string) (map[string]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keysCalls++
	return f.keys, f.keysErr
}

func (f *fakeBranchSource) MainlineFilterKey(context.Context, biz.Identity, string, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.leafCalls++
	return f.leaf, f.leafErr
}

// fakeRunTracker 是 runTracker 替身：hit 控制登记命中，emitErr 注入 emit
// 失败（含 ErrRunNotInFlight 形态），成功 emit 记录卡片。
type fakeRunTracker struct {
	mu      sync.Mutex
	hit     bool
	emitErr error
	emitted []TaskRunCard
}

func (f *fakeRunTracker) get(string, string) (*aguirunner.Run, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return deadRun(), f.hit
}

func (f *fakeRunTracker) emit(_ context.Context, _, _ string, evt aguievents.Event) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.emitErr != nil {
		return f.emitErr
	}
	if custom, ok := evt.(*aguievents.CustomEvent); ok {
		if card, ok := custom.Value.(TaskRunCard); ok {
			f.emitted = append(f.emitted, card)
		}
	}
	return nil
}

func (f *fakeRunTracker) emittedCards() []TaskRunCard {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]TaskRunCard(nil), f.emitted...)
}

// fakeWakeRunner 是 aguirunner.Runner 替身：err 注入 Run 失败（含
// ErrRunAlreadyExists），成功返回记录在案的通道（收尾统一 close，放行回
// 送器的排空 goroutine）。
type fakeWakeRunner struct {
	mu     sync.Mutex
	err    error
	calls  int
	ctxs   []context.Context
	inputs []*adapter.RunAgentInput
	chans  []chan aguievents.Event
}

func (r *fakeWakeRunner) Run(ctx context.Context, input *adapter.RunAgentInput) (<-chan aguievents.Event, error) {
	r.mu.Lock()
	r.calls++
	r.ctxs = append(r.ctxs, ctx)
	r.inputs = append(r.inputs, input)
	err := r.err
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	ch := make(chan aguievents.Event)
	r.mu.Lock()
	r.chans = append(r.chans, ch)
	r.mu.Unlock()
	return ch, nil
}

func (r *fakeWakeRunner) callsMade() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func (r *fakeWakeRunner) lastCall() (context.Context, *adapter.RunAgentInput) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.inputs) == 0 {
		return nil, nil
	}
	return r.ctxs[len(r.ctxs)-1], r.inputs[len(r.inputs)-1]
}

func (r *fakeWakeRunner) closeChannels() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ch := range r.chans {
		close(ch)
	}
	r.chans = nil
}

// fakeTaskrunController 是 taskrunruntime.Controller 替身：只实现 Get 的
// normalize 视图返回，其余按 NotFound 拒绝。
type fakeTaskrunController struct {
	mu    sync.Mutex
	views map[string]*taskrunruntime.Run
	gets  []string
}

func (c *fakeTaskrunController) Get(_ context.Context, runID string) (*taskrunruntime.Run, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gets = append(c.gets, runID)
	if view, ok := c.views[runID]; ok {
		return view, nil
	}
	return nil, taskrunruntime.ErrRunNotFound
}

func (c *fakeTaskrunController) Spawn(context.Context, taskrunruntime.SpawnRequest) (taskrunruntime.Run, error) {
	return taskrunruntime.Run{}, taskrunruntime.ErrRunNotFound
}

func (c *fakeTaskrunController) List(context.Context, taskrunruntime.ListFilter) ([]taskrunruntime.Run, error) {
	return nil, nil
}

func (c *fakeTaskrunController) Cancel(context.Context, string) (*taskrunruntime.Run, bool, error) {
	return nil, false, taskrunruntime.ErrRunNotFound
}

func (c *fakeTaskrunController) Wait(context.Context, string) (*taskrunruntime.Run, error) {
	return nil, taskrunruntime.ErrRunNotFound
}

func (c *fakeTaskrunController) gotRuns() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.gets...)
}

// returnTestEnv 是回送器测试环境：repo / tracker / source 预置后构造。
type returnTestEnv struct {
	repo    *fakeReturnRepo
	tracker *fakeRunTracker
	source  *fakeBranchSource
	gate    *runGate
	d       *returnDeliverer
	runner  *fakeWakeRunner
}

// newReturnTestDeliverer 构造被测回送器：mutate 在装配前改预置字段（置
// gate / 清空 source 模拟无树 / 预置锚点等）；runner 恒绑定并注册通道收
// 尾清理；newID 换成确定性序列。
func newReturnTestDeliverer(t *testing.T, mutate func(env *returnTestEnv)) *returnTestEnv {
	t.Helper()
	env := &returnTestEnv{
		repo:    &fakeReturnRepo{},
		tracker: &fakeRunTracker{},
		source:  &fakeBranchSource{},
	}
	if mutate != nil {
		mutate(env)
	}
	env.d = newReturnDeliverer(biz.NewTaskRunUsecase(env.repo), env.source, env.tracker, env.gate, returnTestAppName, returnQuietLogger())
	seq := 0
	env.d.newID = func() string {
		seq++
		return "id-" + strconv.Itoa(seq)
	}
	env.runner = &fakeWakeRunner{}
	t.Cleanup(env.runner.closeChannels)
	env.d.bind(env.runner)
	return env
}

func returnQuietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// returnAnchor 构造一条最简锚点（终态 completed，缺省字段按需覆盖）。
func returnAnchor(runID, branchKey string) *biz.TaskReturn {
	return &biz.TaskReturn{
		TenantID:        returnTestTenant,
		UserID:          returnTestUserID,
		ParentSessionID: returnTestThread,
		RunID:           runID,
		BranchKey:       branchKey,
		Status:          biz.TaskRunStatusCompleted,
	}
}

func awaitReturnCond(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("taskrun return condition not met within 5s: %s", what)
}

func delivererCardCount(d *returnDeliverer) int {
	d.cardMu.Lock()
	defer d.cardMu.Unlock()
	return len(d.cards)
}

func TestVisibleOnMainline_branchKeyForms(t *testing.T) {
	cases := []struct {
		name      string
		branchKey string
		keys      map[string]bool
		want      bool
	}{
		{"emptyKeyNoTree", "", nil, true},
		{"emptyKeyWithTree", "", map[string]bool{"k": true}, false},
		{"keyHitMainline", "k", map[string]bool{"k": true}, true},
		{"keyOffMainline", "k", map[string]bool{"k": false}, false},
		{"keyWithNilKeys", "k", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := visibleOnMainline(tc.branchKey, tc.keys); got != tc.want {
				t.Fatalf("visibleOnMainline(%q, %v) = %v, want %v", tc.branchKey, tc.keys, got, tc.want)
			}
		})
	}
}

func TestDeliverThread_parentInFlight_emitsCardsWithoutClaiming(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.pending = []*biz.TaskReturn{returnAnchor("task-a", "k-main")}
		env.tracker.hit = true
		env.source.keys = map[string]bool{"k-main": true}
	})

	got := env.d.DeliverOnOpen(context.Background(), returnTestAuth, returnTestThread)

	if got != "" {
		t.Fatalf("wake run id = %q, want empty while parent in flight", got)
	}
	if calls := env.runner.callsMade(); calls != 0 {
		t.Fatalf("wake runner calls = %d, want 0 while parent in flight", calls)
	}
	if claims := env.repo.claimsSnapshot(); len(claims) != 0 {
		t.Fatalf("claims = %d, want 0 while parent in flight", len(claims))
	}
	emitted := env.tracker.emittedCards()
	if len(emitted) != 1 {
		t.Fatalf("emitted cards = %d, want 1", len(emitted))
	}
	// 无卡片快照时回落锚点行字段：Status 取锚点、ChildSessionID 为空。
	want := TaskRunCard{Origin: taskRunEventOrigin, TaskID: "task-a", RunID: "task-a", Status: "completed"}
	if emitted[0] != want {
		t.Fatalf("emitted card = %+v, want %+v", emitted[0], want)
	}
}

func TestDeliverThread_parentEmitNotInFlight_fallsBackToWake(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.pending = []*biz.TaskReturn{returnAnchor("task-a", "k-main")}
		env.tracker.hit = true
		env.tracker.emitErr = fmt.Errorf("agent: %w: t-1:7 th-parent", ErrRunNotInFlight)
		env.source.keys = map[string]bool{"k-main": true}
	})

	got := env.d.DeliverOnOpen(context.Background(), returnTestAuth, returnTestThread)

	if !strings.HasPrefix(got, taskRunWakeRunIDPrefix) {
		t.Fatalf("wake run id = %q, want %q prefix after emit not-in-flight", got, taskRunWakeRunIDPrefix)
	}
	if calls := env.runner.callsMade(); calls != 1 {
		t.Fatalf("wake runner calls = %d, want 1", calls)
	}
	claims := env.repo.claimsSnapshot()
	if len(claims) != 1 || claims[0].delivered != got {
		t.Fatalf("claims = %+v, want one claim delivered as %q", claims, got)
	}
}

func TestDeliverThread_registryRunClosed_fallsThroughToWake(t *testing.T) {
	// 真实登记表 + 零值运行句柄（Emit 恒返回运行已结束）：get 命中但 emit
	// 报不在途，视同未命中继续唤醒。
	reg := newRunRegistry(nil)
	reg.put(returnTestUserKey, returnTestThread, deadRun())
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.pending = []*biz.TaskReturn{returnAnchor("task-a", "k-main")}
		env.source.keys = map[string]bool{"k-main": true}
	})
	env.d.reg = reg

	got := env.d.DeliverOnOpen(context.Background(), returnTestAuth, returnTestThread)

	if got == "" {
		t.Fatal("wake run id = empty, want a wake after registry run closed")
	}
	if claims := env.repo.claimsSnapshot(); len(claims) != 1 {
		t.Fatalf("claims = %d, want 1 after registry run closed", len(claims))
	}
}

func TestDeliverThread_parentIdle_claimsAnchorsAndStartsWakeRun(t *testing.T) {
	card := TaskRunCard{Origin: taskRunEventOrigin, TaskID: "task-a", RunID: "task-a",
		ChildSessionID: "cs-a", Status: "completed", Summary: "all done"}
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.pending = []*biz.TaskReturn{returnAnchor("task-a", "k-main")}
		env.source.keys = map[string]bool{"k-main": true}
		env.source.leaf = "leaf-q"
	})
	env.d.putCard(card)

	got := env.d.DeliverOnOpen(context.Background(), returnTestAuth, returnTestThread)

	if got != "taskresult-id-1" {
		t.Fatalf("wake run id = %q, want taskresult-id-1 (injected id sequence)", got)
	}
	ctx, input := env.runner.lastCall()
	if ctx == nil || input == nil {
		t.Fatal("wake runner never called, want one run")
	}
	if auth, ok := biz.IdentityFromContext(ctx); !ok || auth != returnTestAuth {
		t.Fatalf("runner ctx identity = (%+v, %v), want %+v", auth, ok, returnTestAuth)
	}
	if input.ThreadID != returnTestThread || input.RunID != got {
		t.Fatalf("wake input = (thread %q, run %q), want (thread %q, run %q)", input.ThreadID, input.RunID, returnTestThread, got)
	}
	if len(input.Messages) != 1 {
		t.Fatalf("wake messages = %d, want 1", len(input.Messages))
	}
	msg := input.Messages[0]
	if msg.ID != "id-2" {
		t.Fatalf("message id = %q, want id-2", msg.ID)
	}
	if msg.Role != aguitypes.RoleUser {
		t.Fatalf("message role = %q, want user", msg.Role)
	}
	if msg.Name != messageNameTaskRun {
		t.Fatalf("message name = %q, want %q", msg.Name, messageNameTaskRun)
	}
	content, _ := msg.Content.(string)
	wantContent := "[taskrun] Background task task-a finished: completed. Summary: all done. Child session cs-a; use read_task_run_transcript for details."
	if content != wantContent {
		t.Fatalf("message content = %q, want %q", content, wantContent)
	}
	props, ok := input.ForwardedProps.(map[string]any)
	if !ok {
		t.Fatalf("forwarded props type = %T, want map[string]any", input.ForwardedProps)
	}
	payload, ok := props[taskRunForwardedProp].([]TaskRunCard)
	if !ok {
		t.Fatalf("forwarded props[%q] type = %T, want []TaskRunCard", taskRunForwardedProp, props[taskRunForwardedProp])
	}
	if len(payload) != 1 || payload[0] != card {
		t.Fatalf("forwarded cards = %+v, want [%+v]", payload, card)
	}
	claims := env.repo.claimsSnapshot()
	wantClaim := fakeReturnClaim{auth: returnTestAuth, threadID: returnTestThread, runID: "task-a", delivered: got, leafKey: "leaf-q"}
	if len(claims) != 1 || claims[0] != wantClaim {
		t.Fatalf("claims = %+v, want [%+v]", claims, wantClaim)
	}
}

func TestDeliverThread_branchMismatch_persistsAnchorWithoutWake(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.pending = []*biz.TaskReturn{returnAnchor("task-a", "k-other")}
		env.source.keys = map[string]bool{"k-main": true}
	})

	got := env.d.DeliverOnOpen(context.Background(), returnTestAuth, returnTestThread)

	if got != "" {
		t.Fatalf("wake run id = %q, want empty for off-mainline anchor", got)
	}
	if claims := env.repo.claimsSnapshot(); len(claims) != 0 {
		t.Fatalf("claims = %d, want 0 for off-mainline anchor", len(claims))
	}
	if calls := env.runner.callsMade(); calls != 0 {
		t.Fatalf("wake runner calls = %d, want 0 for off-mainline anchor", calls)
	}
}

func TestDeliverThread_noTreeSession_emptyBranchVisibleNonEmptyHidden(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.pending = []*biz.TaskReturn{
			returnAnchor("task-empty", ""),
			returnAnchor("task-branched", "k1"),
		}
		env.source = nil // dialogue nil：未启用对话树
		env.tracker = nil
	})

	got := env.d.DeliverOnOpen(context.Background(), returnTestAuth, returnTestThread)

	if got == "" {
		t.Fatal("wake run id = empty, want a wake for the empty-branch anchor")
	}
	claims := env.repo.claimsSnapshot()
	if len(claims) != 1 {
		t.Fatalf("claims = %d, want exactly the empty-branch anchor claim", len(claims))
	}
	if claims[0].runID != "task-empty" {
		t.Fatalf("claimed run id = %q, want task-empty", claims[0].runID)
	}
	if claims[0].leafKey != "" {
		t.Fatalf("claim leaf key = %q, want empty without dialogue tree", claims[0].leafKey)
	}
}

func TestDeliverThread_multipleVisibleAnchors_mergedIntoSingleWake(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.pending = []*biz.TaskReturn{
			returnAnchor("task-a", "k-main"),
			returnAnchor("task-b", "k-main"),
		}
		env.source.keys = map[string]bool{"k-main": true}
		env.source.leaf = "leaf-q"
	})

	got := env.d.DeliverOnOpen(context.Background(), returnTestAuth, returnTestThread)

	if got == "" {
		t.Fatal("wake run id = empty, want one merged wake")
	}
	claims := env.repo.claimsSnapshot()
	if len(claims) != 2 {
		t.Fatalf("claims = %d, want 2", len(claims))
	}
	for _, claim := range claims {
		if claim.delivered != got {
			t.Fatalf("claim %+v delivered = %q, want the single wake id %q", claim, claim.delivered, got)
		}
	}
	_, input := env.runner.lastCall()
	content, _ := input.Messages[0].Content.(string)
	lines := strings.Split(content, "\n")
	if len(lines) != 2 {
		t.Fatalf("wake message lines = %d, want 2 (%q)", len(lines), content)
	}
	props := input.ForwardedProps.(map[string]any)
	payload := props[taskRunForwardedProp].([]TaskRunCard)
	if len(payload) != 2 {
		t.Fatalf("forwarded cards = %d, want 2", len(payload))
	}
}

func TestDeliverThread_partialClaimFailure_wakesWithClaimedOnly(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.pending = []*biz.TaskReturn{
			returnAnchor("task-a", "k-main"),
			returnAnchor("task-b", "k-main"),
		}
		env.repo.claimOK = map[string]bool{"task-b": false}
		env.source.keys = map[string]bool{"k-main": true}
	})

	got := env.d.DeliverOnOpen(context.Background(), returnTestAuth, returnTestThread)

	if got == "" {
		t.Fatal("wake run id = empty, want a wake with the claimed anchor only")
	}
	_, input := env.runner.lastCall()
	props := input.ForwardedProps.(map[string]any)
	payload := props[taskRunForwardedProp].([]TaskRunCard)
	if len(payload) != 1 || payload[0].TaskID != "task-a" {
		t.Fatalf("forwarded cards = %+v, want only task-a", payload)
	}
	content, _ := input.Messages[0].Content.(string)
	if strings.Contains(content, "task-b") {
		t.Fatalf("wake message = %q, want only the claimed task-a line", content)
	}
}

func TestDeliverThread_mainlineKeysFailed_noWakeNoClaim(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.pending = []*biz.TaskReturn{returnAnchor("task-a", "k-main")}
		env.source.keysErr = errors.New("db unavailable")
	})

	got := env.d.DeliverOnOpen(context.Background(), returnTestAuth, returnTestThread)

	if got != "" {
		t.Fatalf("wake run id = %q, want empty when mainline keys fail", got)
	}
	if claims := env.repo.claimsSnapshot(); len(claims) != 0 {
		t.Fatalf("claims = %d, want 0 when mainline keys fail", len(claims))
	}
	if calls := env.runner.callsMade(); calls != 0 {
		t.Fatalf("wake runner calls = %d, want 0 when mainline keys fail", calls)
	}
}

func TestDeliverThread_leafKeyFailed_releasesGateWithoutClaim(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.pending = []*biz.TaskReturn{returnAnchor("task-a", "k-main")}
		env.source.keys = map[string]bool{"k-main": true}
		env.source.leafErr = errors.New("leaf lookup failed")
		env.gate = newRunGate(1, nil)
	})

	got := env.d.DeliverOnOpen(context.Background(), returnTestAuth, returnTestThread)

	if got != "" {
		t.Fatalf("wake run id = %q, want empty when leaf key fails", got)
	}
	if claims := env.repo.claimsSnapshot(); len(claims) != 0 {
		t.Fatalf("claims = %d, want 0 when leaf key fails", len(claims))
	}
	if !env.gate.acquire(returnTestUserKey) {
		t.Fatal("gate slot not released after leaf key failure")
	}
	env.gate.release(returnTestUserKey)
}

func TestDeliverThread_gateFull_noWakeNoClaim(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.pending = []*biz.TaskReturn{returnAnchor("task-a", "k-main")}
		env.source.keys = map[string]bool{"k-main": true}
		env.gate = newRunGate(1, nil)
	})
	if !env.gate.acquire(returnTestUserKey) {
		t.Fatal("pre-occupying the single gate slot failed")
	}

	got := env.d.DeliverOnOpen(context.Background(), returnTestAuth, returnTestThread)

	if got != "" {
		t.Fatalf("wake run id = %q, want empty when gate is full", got)
	}
	if claims := env.repo.claimsSnapshot(); len(claims) != 0 {
		t.Fatalf("claims = %d, want 0 when gate is full", len(claims))
	}
	if calls := env.runner.callsMade(); calls != 0 {
		t.Fatalf("wake runner calls = %d, want 0 when gate is full", calls)
	}
	env.gate.release(returnTestUserKey)
}

func TestDeliverThread_wakeRunFailed_releasesClaimsAndGate(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.pending = []*biz.TaskReturn{returnAnchor("task-a", "k-main")}
		env.source.keys = map[string]bool{"k-main": true}
		env.gate = newRunGate(1, nil)
	})
	env.runner.err = errors.New("model unavailable")

	got := env.d.DeliverOnOpen(context.Background(), returnTestAuth, returnTestThread)

	if got != "" {
		t.Fatalf("wake run id = %q, want empty after runner failure", got)
	}
	claims := env.repo.claimsSnapshot()
	releases := env.repo.releasesSnapshot()
	if len(claims) != 1 || len(releases) != 1 {
		t.Fatalf("claims = %d, releases = %d, want one of each", len(claims), len(releases))
	}
	if releases[0].runID != claims[0].runID || releases[0].delivered != claims[0].delivered {
		t.Fatalf("release = %+v, want the rollback of claim %+v", releases[0], claims[0])
	}
	if releases[0].delivered == "" {
		t.Fatal("release delivered credential is empty, want the wake run id")
	}
	if !env.gate.acquire(returnTestUserKey) {
		t.Fatal("gate slot not released after wake run failure")
	}
	env.gate.release(returnTestUserKey)
}

func TestDeliverThread_wakeRunAlreadyExists_rollsBackClaimsAndGate(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.pending = []*biz.TaskReturn{returnAnchor("task-a", "k-main")}
		env.source.keys = map[string]bool{"k-main": true}
		env.gate = newRunGate(1, nil)
	})
	env.runner.err = aguirunner.ErrRunAlreadyExists

	got := env.d.DeliverOnOpen(context.Background(), returnTestAuth, returnTestThread)

	if got != "" {
		t.Fatalf("wake run id = %q, want empty on ErrRunAlreadyExists", got)
	}
	claims := env.repo.claimsSnapshot()
	releases := env.repo.releasesSnapshot()
	if len(claims) != 1 || len(releases) != 1 {
		t.Fatalf("claims = %d, releases = %d, want rollback of the single claim", len(claims), len(releases))
	}
	if releases[0].delivered != claims[0].delivered {
		t.Fatalf("release delivered = %q, want the rolled-back claim credential %q", releases[0].delivered, claims[0].delivered)
	}
	if !env.gate.acquire(returnTestUserKey) {
		t.Fatal("gate slot not released on ErrRunAlreadyExists")
	}
	env.gate.release(returnTestUserKey)
}

func TestDeliverThread_runnerNotBound_rollsBackWithoutWake(t *testing.T) {
	repo := &fakeReturnRepo{pending: []*biz.TaskReturn{returnAnchor("task-a", "k-main")}}
	source := &fakeBranchSource{keys: map[string]bool{"k-main": true}}
	d := newReturnDeliverer(biz.NewTaskRunUsecase(repo), source, &fakeRunTracker{}, nil, returnTestAppName, returnQuietLogger())
	d.newID = func() string { return "id-1" } // 不 bind runner

	got := d.DeliverOnOpen(context.Background(), returnTestAuth, returnTestThread)

	if got != "" {
		t.Fatalf("wake run id = %q, want empty without a bound runner", got)
	}
	releases := repo.releasesSnapshot()
	if len(releases) != 1 || releases[0].delivered != "taskresult-id-1" {
		t.Fatalf("releases = %+v, want rollback of the claimed wake id taskresult-id-1", releases)
	}
}

func TestOnBranchChanged_deliversSynchronously(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.pending = []*biz.TaskReturn{returnAnchor("task-a", "k-main")}
		env.source.keys = map[string]bool{"k-main": true}
	})

	env.d.OnBranchChanged(context.Background(), returnTestAuth, returnTestThread)

	// 同步契约：返回时认领与唤醒均已发生（切回分支后 history 立即可命中）。
	if claims := env.repo.claimsSnapshot(); len(claims) != 1 {
		t.Fatalf("claims = %d, want 1 synchronously after branch switch", len(claims))
	}
	if calls := env.runner.callsMade(); calls != 1 {
		t.Fatalf("wake runner calls = %d, want 1 synchronously after branch switch", calls)
	}
}

func TestOnRunEnded_wakeRun_releasesGateAndRedispatches(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.pending = []*biz.TaskReturn{returnAnchor("task-a", "k-main")}
		env.source.keys = map[string]bool{"k-main": true}
		env.gate = newRunGate(1, nil)
	})
	wake1 := env.d.DeliverOnOpen(context.Background(), returnTestAuth, returnTestThread)
	if wake1 == "" {
		t.Fatal("first wake did not start")
	}
	if env.gate.acquire(returnTestUserKey) {
		t.Fatal("gate slot should be held by the running wake")
	}

	// 第一轮唤醒运行收尾：释放 gate 并补投第二轮（新锚点 task-b）。
	env.repo.setPending(returnAnchor("task-b", "k-main"))
	env.d.onRunEnded(returnTestUserKey, returnTestThread, wake1)
	awaitReturnCond(t, "second wake claimed task-b", func() bool {
		for _, claim := range env.repo.claimsSnapshot() {
			if claim.runID == "task-b" {
				return true
			}
		}
		return false
	})
	wake2 := ""
	for _, claim := range env.repo.claimsSnapshot() {
		if claim.runID == "task-b" {
			wake2 = claim.delivered
		}
	}
	if wake2 == "" || wake2 == wake1 {
		t.Fatalf("second wake id = %q, want a fresh id different from %q", wake2, wake1)
	}
	// 第二轮唤醒在途：gate 由它持有；清空锚点后收尾不再触发第三轮。
	env.repo.setPending()
	if env.gate.acquire(returnTestUserKey) {
		t.Fatal("gate slot should be held by the second wake before its end")
	}
	env.d.onRunEnded(returnTestUserKey, returnTestThread, wake2)
	if !env.gate.acquire(returnTestUserKey) {
		t.Fatal("gate slot not released after the second wake ended")
	}
	env.gate.release(returnTestUserKey)
}

func TestOnRunEnded_nonWakeRun_redispatchesWithoutGateRelease(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.pending = []*biz.TaskReturn{returnAnchor("task-a", "k-main")}
		env.source.keys = map[string]bool{"k-main": true}
		env.gate = newRunGate(1, nil)
	})
	// 用户自己的对话运行占用唯一的 gate 槽（非唤醒运行收尾）。
	if !env.gate.acquire(returnTestUserKey) {
		t.Fatal("pre-occupying the single gate slot failed")
	}

	env.d.onRunEnded(returnTestUserKey, returnTestThread, "run-user-1")
	awaitReturnCond(t, "redelivery attempted", func() bool {
		return env.repo.listPendingCallsCount() >= 1
	})
	// 沉淀窗口：若 gate 被误释放，补投必然已通过 gate 产生认领与唤醒。
	time.Sleep(100 * time.Millisecond)
	if claims := env.repo.claimsSnapshot(); len(claims) != 0 {
		t.Fatalf("claims = %d, want 0 while the user run holds the gate", len(claims))
	}
	if calls := env.runner.callsMade(); calls != 0 {
		t.Fatalf("wake runner calls = %d, want 0 while the user run holds the gate", calls)
	}
	env.gate.release(returnTestUserKey)
}

func TestOnRunUpdate_nonTerminalRun_skipped(t *testing.T) {
	env := newReturnTestDeliverer(t, nil)
	run := taskrunruntime.Run{
		ID: "task-a", OwnerUserID: returnTestUserKey, ParentSessionID: returnTestThread,
		Status: taskrunruntime.StatusRunning,
	}

	env.d.OnRunUpdate(context.Background(), run)

	if ensures := env.repo.ensuresSnapshot(); len(ensures) != 0 {
		t.Fatalf("ensures = %d, want 0 for a non-terminal run", len(ensures))
	}
	if n := delivererCardCount(env.d); n != 0 {
		t.Fatalf("card snapshots = %d, want 0 for a non-terminal run", n)
	}
	if calls := env.runner.callsMade(); calls != 0 {
		t.Fatalf("wake runner calls = %d, want 0 for a non-terminal run", calls)
	}
}

func TestOnRunUpdate_ownerUndecodable_skipped(t *testing.T) {
	env := newReturnTestDeliverer(t, nil)
	run := taskrunruntime.Run{
		ID: "task-a", OwnerUserID: "not-a-user-key", ParentSessionID: returnTestThread,
		Status: taskrunruntime.StatusCompleted,
	}

	env.d.OnRunUpdate(context.Background(), run)

	if ensures := env.repo.ensuresSnapshot(); len(ensures) != 0 {
		t.Fatalf("ensures = %d, want 0 for an undecodable owner", len(ensures))
	}
	if n := delivererCardCount(env.d); n != 0 {
		t.Fatalf("card snapshots = %d, want 0 for an undecodable owner", n)
	}
	if calls := env.runner.callsMade(); calls != 0 {
		t.Fatalf("wake runner calls = %d, want 0 for an undecodable owner", calls)
	}
}

func TestOnRunUpdate_ensureReturnFailed_noDelivery(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.ensureErr = errors.New("db down")
	})
	run := taskrunruntime.Run{
		ID: "task-a", OwnerUserID: returnTestUserKey, ParentSessionID: returnTestThread,
		Status:   taskrunruntime.StatusCompleted,
		Metadata: map[string]string{taskRunMetadataBranchKey: "k-main"},
	}

	env.d.OnRunUpdate(context.Background(), run)

	// OnRunUpdate 在锚点落库失败时不投递（无 goroutine），断言确定。
	ensures := env.repo.ensuresSnapshot()
	if len(ensures) != 1 {
		t.Fatalf("ensures = %d, want the attempted anchor write", len(ensures))
	}
	if claims := env.repo.claimsSnapshot(); len(claims) != 0 {
		t.Fatalf("claims = %d, want 0 when the anchor write fails", len(claims))
	}
	if calls := env.runner.callsMade(); calls != 0 {
		t.Fatalf("wake runner calls = %d, want 0 when the anchor write fails", calls)
	}
}

func TestOnRunUpdate_terminalRun_ensuresAnchorThenDelivers(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.source.keys = map[string]bool{"k-main": true}
		env.source.leaf = "leaf-q"
	})
	run := taskrunruntime.Run{
		ID: "task-a", OwnerUserID: returnTestUserKey, ParentSessionID: returnTestThread,
		ChildSessionID: "cs-a", Status: taskrunruntime.StatusCompleted, Summary: "ok",
		Metadata: map[string]string{taskRunMetadataBranchKey: "k-main"},
	}

	env.d.OnRunUpdate(context.Background(), run)

	awaitReturnCond(t, "anchor claimed after terminal update", func() bool {
		return len(env.repo.claimsSnapshot()) >= 1
	})
	ensures := env.repo.ensuresSnapshot()
	if len(ensures) != 1 {
		t.Fatalf("ensures = %d, want 1", len(ensures))
	}
	ensure := ensures[0]
	if ensure.ParentSessionID != returnTestThread || ensure.RunID != "task-a" ||
		ensure.BranchKey != "k-main" || ensure.Status != biz.TaskRunStatusCompleted {
		t.Fatalf("ensure = %+v, want (thread %s, run task-a, branch k-main, completed)",
			ensure, returnTestThread)
	}
	claims := env.repo.claimsSnapshot()
	if len(claims) != 1 || !strings.HasPrefix(claims[0].delivered, taskRunWakeRunIDPrefix) {
		t.Fatalf("claims = %+v, want one wake claim with %q prefix", claims, taskRunWakeRunIDPrefix)
	}
	if claims[0].leafKey != "leaf-q" {
		t.Fatalf("claim leaf key = %q, want leaf-q", claims[0].leafKey)
	}
	if calls := env.runner.callsMade(); calls != 1 {
		t.Fatalf("wake runner calls = %d, want 1", calls)
	}
}

func TestConsumeInBand_claimHit_deletesCardWithoutWake(t *testing.T) {
	env := newReturnTestDeliverer(t, nil)
	env.d.putCard(TaskRunCard{Origin: taskRunEventOrigin, TaskID: "task-a", RunID: "task-a",
		ChildSessionID: "cs-a", Status: "completed", Summary: "done"})
	run := taskrunruntime.Run{ID: "task-a", ParentSessionID: returnTestThread, Status: taskrunruntime.StatusCompleted}

	env.d.consumeInBand(context.Background(), returnTestAuth, run)

	claims := env.repo.claimsSnapshot()
	if len(claims) != 1 {
		t.Fatalf("claims = %d, want the in-band claim", len(claims))
	}
	want := fakeReturnClaim{auth: returnTestAuth, threadID: returnTestThread, runID: "task-a", delivered: "", leafKey: ""}
	if claims[0] != want {
		t.Fatalf("claim = %+v, want in-band form %+v", claims[0], want)
	}
	if n := delivererCardCount(env.d); n != 0 {
		t.Fatalf("card snapshots = %d, want 0 after in-band consumption", n)
	}
	if calls := env.runner.callsMade(); calls != 0 {
		t.Fatalf("wake runner calls = %d, want 0 for in-band consumption", calls)
	}
}

func TestConsumeInBand_claimMiss_keepsCardQuietly(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.claimOK = map[string]bool{"task-a": false}
	})
	env.d.putCard(TaskRunCard{Origin: taskRunEventOrigin, TaskID: "task-a", RunID: "task-a", Status: "completed"})
	run := taskrunruntime.Run{ID: "task-a", ParentSessionID: returnTestThread, Status: taskrunruntime.StatusCompleted}

	env.d.consumeInBand(context.Background(), returnTestAuth, run)

	if len(env.repo.claimsSnapshot()) != 1 {
		t.Fatal("in-band claim was not attempted")
	}
	if n := delivererCardCount(env.d); n != 1 {
		t.Fatalf("card snapshots = %d, want the card kept on a missed claim", n)
	}
	if calls := env.runner.callsMade(); calls != 0 {
		t.Fatalf("wake runner calls = %d, want 0 on a missed claim", calls)
	}
}

func TestRedeliverAfterRestart_prewarmedCards_wakeCarriesFullCard(t *testing.T) {
	// 重启前已终态的运行不再有 OnRunUpdate，锚点的完整卡片只能来自预热。
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.load = []*biz.TaskRun{{
			ID: "task-old", TenantID: returnTestTenant, UserID: returnTestUserID,
			ParentSessionID: returnTestThread, ChildSessionID: "cs-old",
			Status: biz.TaskRunStatusCompleted, Summary: "old done",
		}}
		anchor := returnAnchor("task-old", "")
		env.repo.pending = []*biz.TaskReturn{anchor}
		env.repo.pendingAll = []*biz.TaskReturn{anchor}
		env.source = nil // 无树会话
	})

	env.d.redeliverAfterRestart(context.Background(), nil, nil)

	awaitReturnCond(t, "prewarmed anchor claimed", func() bool {
		return len(env.repo.claimsSnapshot()) >= 1
	})
	claims := env.repo.claimsSnapshot()
	if len(claims) != 1 || claims[0].runID != "task-old" || claims[0].leafKey != "" {
		t.Fatalf("claims = %+v, want one empty-branch claim of task-old", claims)
	}
	_, input := env.runner.lastCall()
	props := input.ForwardedProps.(map[string]any)
	payload := props[taskRunForwardedProp].([]TaskRunCard)
	want := TaskRunCard{Origin: taskRunEventOrigin, TaskID: "task-old", RunID: "task-old",
		ChildSessionID: "cs-old", Status: "completed", Summary: "old done"}
	if len(payload) != 1 || payload[0] != want {
		t.Fatalf("forwarded card = %+v, want the prewarmed full card %+v", payload, want)
	}
}

func TestRedeliverAfterRestart_interruptedRun_usesNormalizedView(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.source.keys = map[string]bool{"k-main": true}
		env.source.leaf = "leaf-q"
	})
	interrupted := taskrunruntime.Run{
		ID: "task-a", OwnerUserID: returnTestUserKey, ParentSessionID: returnTestThread,
		Status:   taskrunruntime.StatusRunning,
		Metadata: map[string]string{taskRunMetadataBranchKey: "k-main"},
	}
	ctrl := &fakeTaskrunController{views: map[string]*taskrunruntime.Run{
		"task-a": {
			ID: "task-a", OwnerUserID: returnTestUserKey, ParentSessionID: returnTestThread,
			ChildSessionID: "cs-a", Status: taskrunruntime.StatusFailed,
			Summary:  "interrupted by previous runtime restart",
			Metadata: map[string]string{taskRunMetadataBranchKey: "k-main"},
		},
	}}

	env.d.redeliverAfterRestart(context.Background(), []taskrunruntime.Run{interrupted}, ctrl)

	awaitReturnCond(t, "interrupted anchor claimed", func() bool {
		return len(env.repo.claimsSnapshot()) >= 1
	})
	if gets := ctrl.gotRuns(); len(gets) != 1 || gets[0] != "task-a" {
		t.Fatalf("controller gets = %v, want the interrupted run reloaded", gets)
	}
	ensures := env.repo.ensuresSnapshot()
	if len(ensures) != 1 || ensures[0].Status != biz.TaskRunStatusFailed || ensures[0].BranchKey != "k-main" {
		t.Fatalf("ensures = %+v, want the normalized failed anchor with branch k-main", ensures)
	}
	_, input := env.runner.lastCall()
	props := input.ForwardedProps.(map[string]any)
	payload := props[taskRunForwardedProp].([]TaskRunCard)
	if len(payload) != 1 || payload[0].Status != "failed" ||
		payload[0].Summary != "interrupted by previous runtime restart" || payload[0].ChildSessionID != "cs-a" {
		t.Fatalf("forwarded card = %+v, want the normalized view card", payload)
	}
}

func TestDeliveredReturns_passesThroughRepoRows(t *testing.T) {
	env := newReturnTestDeliverer(t, func(env *returnTestEnv) {
		env.repo.delivered = []*biz.TaskReturn{returnAnchor("task-a", "k-main")}
	})

	got, err := env.d.DeliveredReturns(context.Background(), returnTestAuth, returnTestThread)

	if err != nil {
		t.Fatalf("DeliveredReturns error = %v, want nil", err)
	}
	if len(got) != 1 || got[0].RunID != "task-a" {
		t.Fatalf("delivered = %+v, want the repo preset row", got)
	}
}
