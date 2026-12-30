package agent

// taskrun 装配（stack.go 十步）的栈级测试：o.taskRun == nil 行为不变（重
// 派路径落前缀通配）；o.taskRun != nil 时六件工具进 preset 工具面（
// start_task_run 为重派装饰器、required 不变）、taskrun 运行时启动、重
// 启补投通道打通、重派端点先于通配命中、回送器经 WithTaskReturner 注入
// 对话树端点、Close 幂等；唤醒 runner 绑定的是中继装饰后的 runner（唤醒
// 运行在场时 relay.Active 命中）。模型与会话存储均为替身，不碰真实依赖。

import (
	"context"
	"errors"
	nethttp "net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"grape/internal/agent/internal/testsupport"
	"grape/internal/biz"

	"github.com/jninng/trpc_agent_go_ack/acktest"
	taskrunruntime "trpc.group/trpc-go/trpc-agent-go/agent/taskrun"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	taskruntools "trpc.group/trpc-go/trpc-agent-go/tool/taskrun"
)

// stackTaskRunRepo 是 TaskRunRepo 的栈级假实现：预置运行行与未消费锚点，
// 记录 EnsureReturn / ClaimReturn 调用，ListPendingReturnsAll 经通道通知
// （重启补投扫描是异步 goroutine，测试经通道同步）。ClaimReturn 以原子
// 认领语义消费锚点（成功即从 pending 摘除），避免补投循环。
type stackTaskRunRepo struct {
	mu      sync.Mutex
	load    []*biz.TaskRun
	pending []*biz.TaskReturn
	claimOK bool

	ensured   []*biz.TaskReturn
	claims    []stackTaskClaim
	pendCalls int
	allSeen   chan struct{}
}

type stackTaskClaim struct {
	parentSessionID    string
	runID              string
	deliveredRunID     string
	deliveredBranchKey string
}

func newStackTaskRunRepo() *stackTaskRunRepo {
	return &stackTaskRunRepo{allSeen: make(chan struct{}, 1)}
}

func (r *stackTaskRunRepo) setLoad(rows ...*biz.TaskRun) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.load = rows
}

func (r *stackTaskRunRepo) setPending(rets ...*biz.TaskReturn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pending = rets
}

func (r *stackTaskRunRepo) LoadRuns(context.Context) ([]*biz.TaskRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*biz.TaskRun(nil), r.load...), nil
}

func (r *stackTaskRunRepo) SaveRuns(context.Context, []*biz.TaskRun) error { return nil }

func (r *stackTaskRunRepo) EnsureReturn(_ context.Context, _ biz.Identity, ret *biz.TaskReturn) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensured = append(r.ensured, ret)
	return nil
}

func (r *stackTaskRunRepo) ClaimReturn(_ context.Context, _ biz.Identity, parentSessionID, runID, deliveredRunID, deliveredBranchKey string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.claimOK {
		return false, nil
	}
	for i, ret := range r.pending {
		if ret != nil && ret.RunID == runID {
			r.pending = append(r.pending[:i], r.pending[i+1:]...)
			r.claims = append(r.claims, stackTaskClaim{
				parentSessionID: parentSessionID, runID: runID,
				deliveredRunID: deliveredRunID, deliveredBranchKey: deliveredBranchKey,
			})
			return true, nil
		}
	}
	return false, nil
}

func (r *stackTaskRunRepo) ReleaseReturn(context.Context, biz.Identity, string, string, string) (bool, error) {
	return false, nil
}

func (r *stackTaskRunRepo) ListPendingReturns(context.Context, biz.Identity, string) ([]*biz.TaskReturn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pendCalls++
	return append([]*biz.TaskReturn(nil), r.pending...), nil
}

func (r *stackTaskRunRepo) ListDeliveredReturns(context.Context, biz.Identity, string) ([]*biz.TaskReturn, error) {
	return nil, nil
}

func (r *stackTaskRunRepo) ListPendingReturnsAll(context.Context) ([]*biz.TaskReturn, error) {
	r.mu.Lock()
	rets := append([]*biz.TaskReturn(nil), r.pending...)
	r.mu.Unlock()
	select {
	case r.allSeen <- struct{}{}:
	default:
	}
	return rets, nil
}

// ensuredRunIDs 取 EnsureReturn 收到的运行 id 集合（异步补投的观察点）。
func (r *stackTaskRunRepo) ensuredRunIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]string, 0, len(r.ensured))
	for _, ret := range r.ensured {
		ids = append(ids, ret.RunID)
	}
	return ids
}

// pendingCallsCount 取 ListPendingReturns 调用次数（history 打开投递的观
// 察点）。
func (r *stackTaskRunRepo) pendingCallsCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pendCalls
}

// claimsSnapshot 取认领记录（唤醒认领的凭证断言）。
func (r *stackTaskRunRepo) claimsSnapshot() []stackTaskClaim {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]stackTaskClaim(nil), r.claims...)
}

// waitAllSeen 等待重启补投扫描（ListPendingReturnsAll）被调用。
func (r *stackTaskRunRepo) waitAllSeen(t *testing.T) {
	t.Helper()
	select {
	case <-r.allSeen:
	case <-time.After(testsupport.WaitLimit):
		t.Fatal("restart redeliver scan not reached within timeout")
	}
}

// newTaskRunTestStack 构造接入 taskrun 的测试栈（内存会话存储 + 替身模
// 型 + 假任务仓储），返回栈本体与带身份的 handler。
func newTaskRunTestStack(t *testing.T, svc session.Service, m model.Model, repo *stackTaskRunRepo, opts ...StackOption) (*Stack, nethttp.Handler) {
	t.Helper()
	stackOpts := append([]StackOption{WithModelOverride(m)}, opts...)
	st, err := NewStackWithOptions(testsupport.StackConf(), nil, svc, NewVectorStore(nil),
		biz.NewUserUsecase(testsupport.NewFakeUserRepo(&biz.User{ID: testsupport.OwnerID, Status: biz.UserStatusEnabled,
			Name: "alice", Nickname: "Alice", Locale: "zh-CN"})),
		testsupport.NewStackKnowledgeSearch(), nil,
		append(stackOpts, WithTaskRunUsecase(biz.NewTaskRunUsecase(repo)))...)
	if err != nil {
		t.Fatalf("build stack: %v", err)
	}
	t.Cleanup(st.Close)
	return st, testsupport.IdentityHandler(st.Handler(), testsupport.Tenant, testsupport.OwnerID)
}

// declSurfaceRecorder 记录末轮请求下发的工具声明（名字与完整 schema）。
type declSurfaceRecorder struct {
	inner model.Model
	mu    sync.Mutex
	names []string
	decls map[string]*tool.Declaration
}

func (r *declSurfaceRecorder) GenerateContent(ctx context.Context, req *model.Request) (<-chan *model.Response, error) {
	r.mu.Lock()
	r.names = nil
	r.decls = make(map[string]*tool.Declaration, len(req.Tools))
	for name, t := range req.Tools {
		r.names = append(r.names, name)
		r.decls[name] = t.Declaration()
	}
	r.mu.Unlock()
	return r.inner.GenerateContent(ctx, req)
}

func (r *declSurfaceRecorder) Info() model.Info { return r.inner.Info() }

func (r *declSurfaceRecorder) snapshot() ([]string, map[string]*tool.Declaration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.names, r.decls
}

// gatingModel 阻塞生成直至 release 关闭，再委托内层模型：唤醒运行的在途
// 窗口由此撑开（中继 Active 断言的观察窗）。
type gatingModel struct {
	inner   model.Model
	release chan struct{}
}

func (m *gatingModel) GenerateContent(ctx context.Context, req *model.Request) (<-chan *model.Response, error) {
	select {
	case <-m.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return m.inner.GenerateContent(ctx, req)
}

func (m *gatingModel) Info() model.Info { return m.inner.Info() }

// waitForWithin 轮询断言直至条件成立或超时。
func waitForWithin(t *testing.T, limit time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s not reached within %s", what, limit)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStack_when_taskRunDisabled_redispatch_route_falls_to_wildcard(t *testing.T) {
	// taskRun 未注入：重派端点不装配，POST 落 AG-UI 前缀通配——通配背后
	// 是框架 chat 处理器（模式 "/" 兜底），空请求体在其输入解析处 400，
	// 响应不是 taskAdmin 的 404 同形 JSON。
	svc, closeSessions, err := testsupport.NewMemorySessionService()
	if err != nil {
		t.Fatalf("build session service: %v", err)
	}
	t.Cleanup(closeSessions)
	st, err := NewStackWithOptions(testsupport.StackConf(), nil, svc, NewVectorStore(nil),
		biz.NewUserUsecase(testsupport.NewFakeUserRepo(&biz.User{ID: testsupport.OwnerID, Status: biz.UserStatusEnabled,
			Name: "alice", Nickname: "Alice", Locale: "zh-CN"})),
		testsupport.NewStackKnowledgeSearch(), nil, WithModelOverride(acktest.NewScriptedModel("idle")))
	if err != nil {
		t.Fatalf("build stack: %v", err)
	}
	t.Cleanup(st.Close)
	if st.taskRun != nil {
		t.Fatalf("stack.taskRun = %v, want nil when usecase not injected", st.taskRun)
	}
	h := testsupport.IdentityHandler(st.Handler(), testsupport.Tenant, testsupport.OwnerID)
	rec := testsupport.PostJSON(t, h, nethttp.MethodPost, "/agui/tasks/x/redispatch", "")
	body := rec.Body.String()
	if rec.Code == nethttp.StatusNotFound && strings.Contains(body, "task not found") {
		t.Fatalf("redispatch must fall to the wildcard, not taskAdmin, got %d:\n%s", rec.Code, body)
	}
	if !strings.Contains(body, "EOF") {
		t.Fatalf("wildcard response must come from the framework chat handler (input parse), got %d:\n%s", rec.Code, body)
	}
}

func TestStack_when_taskRunEnabled_six_tools_surface_with_redispatch_decorator(t *testing.T) {
	// 六件以 preset 形态进入模型工具面：start_task_run 的声明是重派装饰
	// 器（追加可选 redispatch_of），required 与框架原声明一致不变。
	rec := &declSurfaceRecorder{inner: acktest.NewScriptedModel("surface",
		acktest.Step{Text: "surface ready"})}
	svc, closeSessions, err := testsupport.NewMemorySessionService()
	if err != nil {
		t.Fatalf("build session service: %v", err)
	}
	t.Cleanup(closeSessions)
	repo := newStackTaskRunRepo()
	st, h := newTaskRunTestStack(t, svc, rec, repo)

	chat := testsupport.StartChat(h, "thread-taskrun-surface", "run-taskrun-surface", "hi")
	types, body := testsupport.ChatEvents(t, chat)
	if !testsupport.HasType(types, "RUN_FINISHED") {
		t.Fatalf("run must finish, types: %v\n%s", types, body)
	}

	names, decls := rec.snapshot()
	six := []string{taskRunToolStart, taskRunToolList, taskRunToolGet, taskRunToolCancel, taskRunToolWait, taskRunToolTranscript}
	for _, want := range six {
		if !containsString(names, want) {
			t.Fatalf("tool surface missing %q: %v", want, names)
		}
	}
	if prop := decls[taskRunToolStart].InputSchema.Properties[spawnArgRedispatchOf]; prop == nil {
		t.Fatalf("start_task_run must be the redispatch decorator (declares %q): %+v",
			spawnArgRedispatchOf, decls[taskRunToolStart].InputSchema)
	}
	rawTools := taskruntools.NewTools(nil)
	raw := rawTools.All()[0].Declaration()
	if !equalStrings(raw.InputSchema.Required, decls[taskRunToolStart].InputSchema.Required) {
		t.Fatalf("required changed: raw %v, decorated %v",
			raw.InputSchema.Required, decls[taskRunToolStart].InputSchema.Required)
	}
	_ = st
}

func TestStack_when_taskRunEnabled_redispatch_endpoint_served_before_wildcard(t *testing.T) {
	// taskRun 注入：重派端点先于通配命中，未知 id 走 taskAdmin 的 404 同
	// 形 JSON（身份在场，控制面可见性收口为 ErrRunNotFound）。
	svc, closeSessions, err := testsupport.NewMemorySessionService()
	if err != nil {
		t.Fatalf("build session service: %v", err)
	}
	t.Cleanup(closeSessions)
	repo := newStackTaskRunRepo()
	_, h := newTaskRunTestStack(t, svc, acktest.NewScriptedModel("route"), repo)

	rec := testsupport.PostJSON(t, h, nethttp.MethodPost, "/agui/tasks/x/redispatch", "")
	if rec.Code != nethttp.StatusNotFound {
		t.Fatalf("status = %d, want 404\n%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "task not found") {
		t.Fatalf("body must be the taskAdmin not-found shape:\n%s", rec.Body.String())
	}
}

func TestStack_when_taskRunEnabled_service_started_and_close_idempotent(t *testing.T) {
	// 运行时已 Start：空 SpawnRequest 返回校验错误而非 ErrNotStarted；
	// Close 重复调用不 panic。
	svc, closeSessions, err := testsupport.NewMemorySessionService()
	if err != nil {
		t.Fatalf("build session service: %v", err)
	}
	t.Cleanup(closeSessions)
	repo := newStackTaskRunRepo()
	st, _ := newTaskRunTestStack(t, svc, acktest.NewScriptedModel("idle"), repo)

	if st.taskRun == nil {
		t.Fatal("stack.taskRun must be set when usecase injected")
	}
	_, err = st.taskRun.Spawn(context.Background(), taskrunruntime.SpawnRequest{})
	if err == nil {
		t.Fatal("spawn with empty request must fail validation on a started service")
	}
	if errors.Is(err, taskrunruntime.ErrNotStarted) {
		t.Fatalf("service must be started, got ErrNotStarted: %v", err)
	}
	st.Close()
	st.Close()
}

func TestStack_when_taskRunEnabled_restart_redeliver_marks_interrupted_and_scans_pending(t *testing.T) {
	// 重启补投：加载即非终态的运行经回送通道落锚点（EnsureReturn 记到运
	// 行 id），未消费锚点的全量扫描（ListPendingReturnsAll）被调用。
	svc, closeSessions, err := testsupport.NewMemorySessionService()
	if err != nil {
		t.Fatalf("build session service: %v", err)
	}
	t.Cleanup(closeSessions)
	repo := newStackTaskRunRepo()
	repo.setLoad(taskRunRow("task-interrupted", biz.TaskRunStatusRunning))
	newTaskRunTestStack(t, svc, acktest.NewScriptedModel("idle"), repo)

	repo.waitAllSeen(t)
	waitForWithin(t, testsupport.WaitLimit, "ensure return for interrupted run", func() bool {
		return containsString(repo.ensuredRunIDs(), "task-interrupted")
	})
}

func TestStack_when_taskRunEnabled_wake_run_binds_relay_decorated_runner(t *testing.T) {
	// 唤醒 runner 绑定的是中继装饰后的实例：重启补投注入的唤醒运行在场
	// 期间 relay.Active 命中且 runId 以 taskresult- 开头；认领凭证记录同
	// 一 runId。若绑定了装饰前的 runner，中继将查无此运行。
	svc, closeSessions, err := testsupport.NewMemorySessionService()
	if err != nil {
		t.Fatalf("build session service: %v", err)
	}
	t.Cleanup(closeSessions)
	release := make(chan struct{})
	gated := &gatingModel{inner: acktest.NewScriptedModel("wake-script",
		acktest.Step{Text: "task result consumed"}), release: release}
	repo := newStackTaskRunRepo()
	repo.claimOK = true
	repo.setPending(&biz.TaskReturn{
		TenantID: testsupport.Tenant, UserID: testsupport.OwnerID,
		ParentSessionID: "thread-taskrun-wake", RunID: "task-wake-1",
		Status: biz.TaskRunStatusCompleted,
	})
	st, _ := newTaskRunTestStack(t, svc, gated, repo)

	// 重启补投 goroutine 扫描未消费锚点后注入唤醒运行。
	repo.waitAllSeen(t)
	userKey := testsupport.OwnerUserKey(t)
	var wakeRunID string
	waitForWithin(t, testsupport.WaitLimit, "wake run in relay", func() bool {
		id, ok := st.relay.Active(userKey, "thread-taskrun-wake")
		wakeRunID = id
		return ok && strings.HasPrefix(id, taskRunWakeRunIDPrefix)
	})
	claims := repo.claimsSnapshot()
	if len(claims) != 1 {
		t.Fatalf("claims = %d, want 1", len(claims))
	}
	if claims[0].deliveredRunID != wakeRunID {
		t.Fatalf("claim deliveredRunID = %q, want %q", claims[0].deliveredRunID, wakeRunID)
	}
	if claims[0].deliveredBranchKey != "" {
		t.Fatalf("claim deliveredBranchKey = %q, want empty without dialogue", claims[0].deliveredBranchKey)
	}

	// 放行模型：运行收尾后中继条目 End，Active 落空；补投不再循环（锚
	// 点已被原子认领消费）。
	close(release)
	waitForWithin(t, testsupport.WaitLimit, "wake run left relay", func() bool {
		_, ok := st.relay.Active(userKey, "thread-taskrun-wake")
		return !ok
	})
}

func TestStack_when_taskRunEnabled_history_delivers_on_open_via_task_returner(t *testing.T) {
	// WithTaskReturner 注入生效：history 打开会话即触发回送器投递（未消
	// 费锚点查询被调用一次）。
	svc, closeSessions, err := testsupport.NewMemorySessionService()
	if err != nil {
		t.Fatalf("build session service: %v", err)
	}
	t.Cleanup(closeSessions)
	repo := newStackTaskRunRepo()
	dialogueUC := biz.NewDialogueUsecase(newAnchorFakeRepo(resumeRepoMainlineIntact()...))
	st, err := NewStackWithOptions(testsupport.StackConf(), nil, svc, NewVectorStore(nil),
		biz.NewUserUsecase(testsupport.NewFakeUserRepo(&biz.User{ID: testsupport.OwnerID, Status: biz.UserStatusEnabled,
			Name: "alice", Nickname: "Alice", Locale: "zh-CN"})),
		testsupport.NewStackKnowledgeSearch(), nil,
		WithModelOverride(acktest.NewScriptedModel("idle")),
		WithDialogueUsecase(dialogueUC),
		WithTaskRunUsecase(biz.NewTaskRunUsecase(repo)))
	if err != nil {
		t.Fatalf("build stack: %v", err)
	}
	t.Cleanup(st.Close)
	h := testsupport.IdentityHandler(st.Handler(), testsupport.Tenant, testsupport.OwnerID)

	rec := testsupport.PostJSON(t, h, nethttp.MethodPost, "/agui/dialogue/history", `{"threadId":"th"}`)
	if n := repo.pendingCallsCount(); n != 1 {
		t.Fatalf("history open must deliver once, list pending calls = %d (http %d)\n%s", n, rec.Code, rec.Body.String())
	}
}

func TestStack_when_taskRunEnabled_model_can_execute_list_task_runs(t *testing.T) {
	// 六件进入 ack 网关与 agent 工具面：脚本模型调用 list_task_runs（
	// allow 分级，无确认直接执行）拿到工具结果。
	svc, closeSessions, err := testsupport.NewMemorySessionService()
	if err != nil {
		t.Fatalf("build session service: %v", err)
	}
	t.Cleanup(closeSessions)
	repo := newStackTaskRunRepo()
	script := acktest.NewScriptedModel("call-list",
		acktest.Step{ToolCalls: []acktest.ToolCallSpec{{
			ID: "call-list-1", Name: taskRunToolList, Args: `{}`,
		}}},
		acktest.Step{Text: "listed"},
	)
	_, h := newTaskRunTestStack(t, svc, script, repo)

	chat := testsupport.StartChat(h, "thread-taskrun-list", "run-taskrun-list", "list my tasks")
	types, body := testsupport.ChatEvents(t, chat)
	if !testsupport.HasType(types, "RUN_FINISHED") {
		t.Fatalf("run must finish, types: %v\n%s", types, body)
	}
	if n := testsupport.CountTypes(types, "TOOL_CALL_RESULT"); n != 1 {
		t.Fatalf("tool call results = %d, want 1\n%s", n, body)
	}
	if testsupport.HasType(types, "TOOL_CONFIRMATION") {
		t.Fatalf("list_task_runs is allow-tier, must not ask confirmation\n%s", body)
	}
	if !strings.Contains(body, taskRunToolList) {
		t.Fatalf("body must carry the %s call\n%s", taskRunToolList, body)
	}
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
