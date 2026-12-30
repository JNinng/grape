package httpapi

// 任务重派端点与对话树端点 taskrun 触发面的直测：redispatch 的身份、
// 错误语义（404 同形，不区分不存在/不可见/非终态/领域故障）、成功视图
// 与审计行；switch 成功后 OnBranchChanged 恰调一次（参数正确）、失败与
// 未启用回送不调。替身实现 TaskRedispatcher / TaskReturner / audit.Hook。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	nethttp "net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"grape/internal/agent/audit"
	"grape/internal/biz"

	taskrunruntime "trpc.group/trpc-go/trpc-agent-go/agent/taskrun"
)

// taskTestAuth 是各用例共用的认证身份。
var taskTestAuth = biz.Identity{TenantID: "t-1", UserID: 7}

// stubTaskRedispatcher 是 TaskRedispatcher 的替身：按预设返回视图或错误，
// 并记录调用事实（身份与路径参数）。
type stubTaskRedispatcher struct {
	run      taskrunruntime.Run
	err      error
	gotRunID string
	gotAuth  biz.Identity
	calls    int
}

func (s *stubTaskRedispatcher) Redispatch(_ context.Context, auth biz.Identity, runID string) (taskrunruntime.Run, error) {
	s.calls++
	s.gotAuth = auth
	s.gotRunID = runID
	if s.err != nil {
		return taskrunruntime.Run{}, s.err
	}
	return s.run, nil
}

// captureAuditHook 是 audit.Hook 的替身：捕获工具调用审计写入。
type captureAuditHook struct {
	mu    sync.Mutex
	calls []*biz.ToolCallRecordInput
}

func (h *captureAuditHook) RecordToolCall(_ context.Context, in *biz.ToolCallRecordInput) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, in)
	return nil
}

func (h *captureAuditHook) RecordConfirmation(context.Context, *biz.ConfirmationRecordInput) error {
	return nil
}

func (h *captureAuditHook) RecordToolCallWithConfirmation(_ context.Context, tool *biz.ToolCallRecordInput, _ *biz.ConfirmationRecordInput) error {
	if tool == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, tool)
	return nil
}

func (h *captureAuditHook) recorded() []*biz.ToolCallRecordInput {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]*biz.ToolCallRecordInput(nil), h.calls...)
}

// mountedTaskAdmin 把 TaskAdmin 按生产形态挂进 ServeMux（方法 + basePath +
// Pattern，{id} 经路径参数取值），返回 mux 供请求打点。
func mountedTaskAdmin(t *testing.T, redispatcher TaskRedispatcher, hook audit.Hook) *nethttp.ServeMux {
	t.Helper()
	mux := nethttp.NewServeMux()
	admin := NewTaskAdmin(redispatcher, hook, nil)
	mux.Handle(nethttp.MethodPost+" "+"/agui"+admin.Pattern(), admin)
	return mux
}

// taskRedispatchDo 以给定身份（nil = 不注入）对挂载后的端点发一次请求。
func taskRedispatchDo(t *testing.T, mux nethttp.Handler, runID string, auth *biz.Identity) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(nethttp.MethodPost, "/agui/tasks/"+runID+"/redispatch", nil)
	if auth != nil {
		req = req.WithContext(biz.WithIdentity(req.Context(), *auth))
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// taskTestRun 是成功用例的新任务视图：派生血缘齐备。
func taskTestRun() taskrunruntime.Run {
	return taskrunruntime.Run{
		ID:              "run-new",
		Status:          taskrunruntime.StatusQueued,
		ParentSessionID: "th-parent",
		ChildSessionID:  "taskrun:run-new:1",
		Metadata:        map[string]string{taskRedispatchedFromKey: "run-old"},
	}
}

func TestTaskRedispatch_withoutIdentity_is401(t *testing.T) {
	stub := &stubTaskRedispatcher{}
	mux := mountedTaskAdmin(t, stub, nil)

	rec := taskRedispatchDo(t, mux, "run-old", nil)

	if rec.Code != nethttp.StatusUnauthorized {
		t.Fatalf("status = %d, want 401\n%s", rec.Code, rec.Body.String())
	}
	if stub.calls != 0 {
		t.Fatalf("redispatcher calls = %d, want 0 (unauthenticated request must be rejected up front)", stub.calls)
	}
}

// TestTaskRedispatch_allNotFoundSources_shareSameBody 固化 404 同形语义：
// 不存在、不可见（实现侧统一 ErrRunNotFound）、非终态（实现侧同样归一）
// 与其他领域故障的响应状态与响应体逐字节相同，不泄露区分点。
func TestTaskRedispatch_allNotFoundSources_shareSameBody(t *testing.T) {
	sources := map[string]func(*stubTaskRedispatcher){
		"not_found": func(s *stubTaskRedispatcher) { s.err = taskrunruntime.ErrRunNotFound },
		"wrapped": func(s *stubTaskRedispatcher) {
			s.err = fmt.Errorf("taskrun: lookup: %w", taskrunruntime.ErrRunNotFound)
		},
		"non_terminal":   func(s *stubTaskRedispatcher) { s.err = taskrunruntime.ErrRunNotFound },
		"domain_failure": func(s *stubTaskRedispatcher) { s.err = errors.New("taskrun: branch lookup failed") },
	}
	var reference string
	for name, seed := range sources {
		t.Run(name, func(t *testing.T) {
			stub := &stubTaskRedispatcher{}
			seed(stub)
			mux := mountedTaskAdmin(t, stub, nil)

			rec := taskRedispatchDo(t, mux, "run-old", &taskTestAuth)

			if rec.Code != nethttp.StatusNotFound {
				t.Fatalf("status = %d, want 404\n%s", rec.Code, rec.Body.String())
			}
			if reference == "" {
				reference = rec.Body.String()
				return
			}
			if rec.Body.String() != reference {
				t.Fatalf("body = %q, want byte-identical %q", rec.Body.String(), reference)
			}
		})
	}
	if reference == "" {
		t.Fatal("no 404 body recorded")
	}
	if !strings.Contains(reference, "task not found") {
		t.Fatalf("404 body %q is not the fixed shape", reference)
	}
}

func TestTaskRedispatch_success_returnsNewRunView(t *testing.T) {
	stub := &stubTaskRedispatcher{run: taskTestRun()}
	mux := mountedTaskAdmin(t, stub, nil)

	rec := taskRedispatchDo(t, mux, "run-old", &taskTestAuth)

	if rec.Code != nethttp.StatusOK {
		t.Fatalf("status = %d, want 200\n%s", rec.Code, rec.Body.String())
	}
	if stub.gotRunID != "run-old" || stub.gotAuth != taskTestAuth {
		t.Fatalf("redispatcher got (runID=%q, auth=%+v), want (run-old, %+v)", stub.gotRunID, stub.gotAuth, taskTestAuth)
	}
	var reply taskRedispatchReply
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatalf("parse reply %s: %v", rec.Body.String(), err)
	}
	if reply.ID != "run-new" {
		t.Fatalf("id = %q, want run-new", reply.ID)
	}
	if reply.Status != "queued" {
		t.Fatalf("status = %q, want queued", reply.Status)
	}
	if reply.ChildSessionID != "taskrun:run-new:1" {
		t.Fatalf("childSessionId = %q, want taskrun:run-new:1", reply.ChildSessionID)
	}
	if reply.ParentSessionID != "th-parent" {
		t.Fatalf("parentSessionId = %q, want th-parent", reply.ParentSessionID)
	}
	if reply.RedispatchedFrom != "run-old" {
		t.Fatalf("redispatchedFrom = %q, want run-old", reply.RedispatchedFrom)
	}
}

func TestTaskRedispatch_success_recordsAuditRow(t *testing.T) {
	run := taskTestRun()
	run.Status = taskrunruntime.StatusCompleted
	stub := &stubTaskRedispatcher{run: run}
	hook := &captureAuditHook{}
	mux := mountedTaskAdmin(t, stub, hook)

	rec := taskRedispatchDo(t, mux, "run-old", &taskTestAuth)

	if rec.Code != nethttp.StatusOK {
		t.Fatalf("status = %d, want 200\n%s", rec.Code, rec.Body.String())
	}
	calls := hook.recorded()
	if len(calls) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(calls))
	}
	row := calls[0]
	if row.ToolCallID != "redispatch:run-new" {
		t.Fatalf("ToolCallID = %q, want redispatch:run-new", row.ToolCallID)
	}
	if row.ToolName != "start_task_run" {
		t.Fatalf("ToolName = %q, want start_task_run", row.ToolName)
	}
	if row.SessionID != "th-parent" {
		t.Fatalf("SessionID = %q, want th-parent", row.SessionID)
	}
	if row.ArgumentsSummary != `{"redispatch_of":"run-old"}` {
		t.Fatalf("ArgumentsSummary = %q, want the redispatch lineage argument", row.ArgumentsSummary)
	}
	if row.ResultSummary != "run-new/completed" {
		t.Fatalf("ResultSummary = %q, want run-new/completed", row.ResultSummary)
	}
	if row.Status != biz.ToolCallStatusSuccess {
		t.Fatalf("Status = %q, want %q", row.Status, biz.ToolCallStatusSuccess)
	}
}

func TestTaskRedispatch_withoutAuditor_skipsAuditRow(t *testing.T) {
	stub := &stubTaskRedispatcher{run: taskTestRun()}
	mux := mountedTaskAdmin(t, stub, nil)

	rec := taskRedispatchDo(t, mux, "run-old", &taskTestAuth)

	if rec.Code != nethttp.StatusOK {
		t.Fatalf("status = %d, want 200 (nil auditor must not fail the endpoint)\n%s", rec.Code, rec.Body.String())
	}
}

// stubTaskReturns 是 TaskReturner 的替身：三个入口可编程并记录调用。
type stubTaskReturns struct {
	wakeRunID    string
	delivered    []*biz.TaskReturn
	deliveredErr error

	deliverCalls  int
	deliveredGot  int
	branchCalls   []branchChangedCall
	deliverThread string
}

type branchChangedCall struct {
	auth     biz.Identity
	threadID string
}

func (s *stubTaskReturns) DeliverOnOpen(_ context.Context, _ biz.Identity, threadID string) string {
	s.deliverCalls++
	s.deliverThread = threadID
	return s.wakeRunID
}

func (s *stubTaskReturns) DeliveredReturns(_ context.Context, _ biz.Identity, _ string) ([]*biz.TaskReturn, error) {
	s.deliveredGot++
	if s.deliveredErr != nil {
		return nil, s.deliveredErr
	}
	return s.delivered, nil
}

func (s *stubTaskReturns) OnBranchChanged(_ context.Context, auth biz.Identity, threadID string) {
	s.branchCalls = append(s.branchCalls, branchChangedCall{auth: auth, threadID: threadID})
}

// switchTestRepo 是 DialogueRepo 的替身：一棵双分叉树（q2a / q2b 同属 a1
// 的分叉组），FindNode / ListThread / Tree 投影可用，SwitchMainline 可编
// 程（switchErr 非 nil 即失败）并记录切换目标。
type switchTestRepo struct {
	switchErr error
	switched  string
}

func (r *switchTestRepo) CreateQuestion(context.Context, biz.Identity, *biz.DialogueNode, string) error {
	return nil
}

func (r *switchTestRepo) SubmitAnswer(context.Context, biz.Identity, *biz.DialogueNode) error {
	return nil
}

func (r *switchTestRepo) FindNode(_ context.Context, _ biz.Identity, nodeID string) (*biz.DialogueNode, error) {
	if nodeID == "q2b" {
		return &biz.DialogueNode{ThreadID: "thread-1", NodeID: "q2b", ParentID: "a1", Kind: biz.DialogueNodeKindQuestion}, nil
	}
	return nil, biz.ErrDialogueNodeNotFound
}

func (r *switchTestRepo) ListThread(context.Context, biz.Identity, string) ([]*biz.DialogueNode, error) {
	return []*biz.DialogueNode{
		{NodeID: "q1", Kind: biz.DialogueNodeKindQuestion},
		{NodeID: "a1", ParentID: "q1", Kind: biz.DialogueNodeKindAnswer},
		{NodeID: "q2a", ParentID: "a1", Kind: biz.DialogueNodeKindQuestion, SiblingOrder: 0},
		{NodeID: "a2a", ParentID: "q2a", Kind: biz.DialogueNodeKindAnswer},
		{NodeID: "q2b", ParentID: "a1", Kind: biz.DialogueNodeKindQuestion, SiblingOrder: 1},
		{NodeID: "a2b", ParentID: "q2b", Kind: biz.DialogueNodeKindAnswer},
	}, nil
}

func (r *switchTestRepo) ListThreads(context.Context, biz.Identity) ([]*biz.DialogueThread, error) {
	return nil, nil
}

func (r *switchTestRepo) ListThreadNames(context.Context, biz.Identity, []string) (map[string]string, error) {
	return map[string]string{}, nil
}

func (r *switchTestRepo) RenameThread(context.Context, biz.Identity, string, string) error {
	return biz.ErrDialogueThreadNotFound
}

func (r *switchTestRepo) SwitchMainline(_ context.Context, _ biz.Identity, _, nodeID string) error {
	if r.switchErr != nil {
		return r.switchErr
	}
	r.switched = nodeID
	return nil
}

// dialogueSwitchRequestDo 以给定身份对对话树端点发一次 switch 请求。
func dialogueSwitchRequestDo(t *testing.T, h nethttp.Handler, auth *biz.Identity) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(nethttp.MethodPost, "/agui/dialogue/switch",
		strings.NewReader(`{"threadId":"thread-1","nodeId":"q2b","direction":"left"}`))
	if auth != nil {
		req = req.WithContext(biz.WithIdentity(req.Context(), *auth))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestDialogueSwitch_onSwitchSuccess_notifiesTaskReturnerOnce(t *testing.T) {
	returns := &stubTaskReturns{}
	repo := &switchTestRepo{}
	h, err := NewDialogue(biz.NewDialogueUsecase(repo), nil, dialogueTestSnapshotter{}, "grape-agent", 0, nil, WithTaskReturner(returns))
	if err != nil {
		t.Fatalf("build dialogue handler: %v", err)
	}

	rec := dialogueSwitchRequestDo(t, h, &taskTestAuth)

	if rec.Code != nethttp.StatusOK {
		t.Fatalf("switch status = %d, want 200\n%s", rec.Code, rec.Body.String())
	}
	if repo.switched != "q2a" {
		t.Fatalf("switched to %q, want q2a (left sibling in the fork group)", repo.switched)
	}
	if len(returns.branchCalls) != 1 {
		t.Fatalf("OnBranchChanged calls = %d, want exactly 1", len(returns.branchCalls))
	}
	if got := returns.branchCalls[0]; got.auth != taskTestAuth || got.threadID != "thread-1" {
		t.Fatalf("OnBranchChanged args = (%+v, %q), want (%+v, thread-1)", got.auth, got.threadID, taskTestAuth)
	}
}

func TestDialogueSwitch_onSwitchFailure_skipsTaskReturner(t *testing.T) {
	returns := &stubTaskReturns{}
	repo := &switchTestRepo{switchErr: biz.ErrDialogueThreadNotFound}
	h, err := NewDialogue(biz.NewDialogueUsecase(repo), nil, dialogueTestSnapshotter{}, "grape-agent", 0, nil, WithTaskReturner(returns))
	if err != nil {
		t.Fatalf("build dialogue handler: %v", err)
	}

	rec := dialogueSwitchRequestDo(t, h, &taskTestAuth)

	if rec.Code != nethttp.StatusNotFound {
		t.Fatalf("switch status = %d, want 404\n%s", rec.Code, rec.Body.String())
	}
	if len(returns.branchCalls) != 0 {
		t.Fatalf("OnBranchChanged calls = %d, want 0 (failed switch must not notify)", len(returns.branchCalls))
	}
}

func TestDialogueSwitch_withoutTaskReturner_switchStillSucceeds(t *testing.T) {
	h, err := NewDialogue(biz.NewDialogueUsecase(&switchTestRepo{}), nil, dialogueTestSnapshotter{}, "grape-agent", 0, nil)
	if err != nil {
		t.Fatalf("build dialogue handler: %v", err)
	}

	rec := dialogueSwitchRequestDo(t, h, &taskTestAuth)

	if rec.Code != nethttp.StatusOK {
		t.Fatalf("switch status = %d, want 200 (nil returns must be a no-op)\n%s", rec.Code, rec.Body.String())
	}
}
