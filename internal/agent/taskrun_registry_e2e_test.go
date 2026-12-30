package agent

// taskrun_registry hooks 的真实框架链路验证：aguirunner.New（内存会话存储
// + 受闸替身模型）挂 trackHook 与 cardHook，证明——
//  1. 运行在途期间登记可查（回送器的父运行在途判定）；
//  2. cardHook 把 forwardedProps 载荷逐条 Emit 成 task_run_result 事件，
//     与登记表的 emit 汇入同一事件流；
//  3. 运行终态关流（框架已等待全部 hook 返回）后登记立即消失，emit 视同
//     不在途——trackHook 在 ctx.Done 后立即返回，不拖住终态。

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"grape/internal/agent/internal/testsupport"
	"grape/internal/biz"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	aguitypes "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	aguirunner "trpc.group/trpc-go/trpc-agent-go/server/agui/runner"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

const (
	taskrunE2EAppName = "grape-agent"
	taskrunE2EThread  = "th-taskrun"
)

// taskrunGateModel 是受闸流式替身模型：首段增量立即发出，收尾等 Release
// ——用例据此把运行停在在途窗口内做登记与 emit 断言。
type taskrunGateModel struct {
	started     chan struct{}
	release     chan struct{}
	startOnce   sync.Once
	releaseOnce sync.Once
}

func newTaskrunGateModel() *taskrunGateModel {
	return &taskrunGateModel{started: make(chan struct{}), release: make(chan struct{})}
}

func (*taskrunGateModel) Info() model.Info { return model.Info{Name: "taskrun-gate"} }

func (m *taskrunGateModel) Started() <-chan struct{} { return m.started }

func (m *taskrunGateModel) Release() { m.releaseOnce.Do(func() { close(m.release) }) }

func (m *taskrunGateModel) GenerateContent(ctx context.Context, _ *model.Request) (<-chan *model.Response, error) {
	m.startOnce.Do(func() { close(m.started) })
	ch := make(chan *model.Response, 2)
	go func() {
		defer close(ch)
		ch <- &model.Response{
			ID: "g-1", Object: model.ObjectTypeChatCompletionChunk, IsPartial: true,
			Choices: []model.Choice{{Index: 0, Delta: model.Message{Role: model.RoleAssistant, Content: "working"}}},
		}
		select {
		case <-m.release:
		case <-ctx.Done():
			return
		}
		stop := "stop"
		ch <- &model.Response{
			ID: "g-1", Object: model.ObjectTypeChatCompletion, Done: true,
			Choices: []model.Choice{{Index: 0, Message: model.Message{Role: model.RoleAssistant, Content: "done"}, FinishReason: &stop}},
		}
	}()
	return ch, nil
}

// awaitTaskrunRegistryGet 轮询登记表直到谓词成立（hook goroutine 的调度
// 裕量），超时即失败。
func awaitTaskrunRegistryGet(t *testing.T, reg *runRegistry, userKey, threadID string, want bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := reg.get(userKey, threadID); ok == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("registry lookup for (%s, %s) never settled to want=%v within 5s", userKey, threadID, want)
}

func TestTaskrunRegistryHooks_realRunner_tracksRunAndEmitsCards(t *testing.T) {
	m := newTaskrunGateModel()
	t.Cleanup(m.Release) // 失败路径也放行，防替身 goroutine 悬挂
	sessSvc := inmemory.NewSessionService()
	t.Cleanup(func() { _ = sessSvc.Close() })
	reg := newRunRegistry(nil)

	coreRunner := runner.NewRunner(taskrunE2EAppName,
		llmagent.New(taskrunE2EAppName, llmagent.WithModel(m)),
		runner.WithSessionService(sessSvc))
	agui := aguirunner.New(coreRunner,
		aguirunner.WithAppName(taskrunE2EAppName),
		aguirunner.WithSessionService(sessSvc),
		aguirunner.WithUserIDResolver(resolveUserID),
		aguirunner.WithRunHook(reg.trackHook()),
		aguirunner.WithRunHook(reg.cardHook()),
	)

	cardA := TaskRunCard{Origin: taskRunEventOrigin, TaskID: "task-a", RunID: "w-a",
		ChildSessionID: "taskrun:task-a:1", Status: "completed", Summary: "first"}
	cardB := TaskRunCard{Origin: taskRunEventOrigin, TaskID: "task-b", RunID: "w-b",
		ChildSessionID: "taskrun:task-b:2", Status: "failed", Summary: "second failed"}
	manual := TaskRunCard{Origin: taskRunEventOrigin, TaskID: "task-manual", Status: "completed"}

	ctx := biz.WithIdentity(context.Background(), biz.Identity{TenantID: testsupport.Tenant, UserID: testsupport.OwnerID})
	input := &adapter.RunAgentInput{
		ThreadID: taskrunE2EThread,
		RunID:    "run-live",
		Messages: []aguitypes.Message{{ID: "u-1", Role: aguitypes.RoleUser, Content: "hi"}},
		ForwardedProps: map[string]any{
			taskRunForwardedProp: []TaskRunCard{cardA, cardB},
		},
	}

	events, err := agui.Run(ctx, input)
	if err != nil {
		t.Fatalf("start run: %v", err)
	}
	var mu sync.Mutex
	cards := map[string]TaskRunCard{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for evt := range events {
			custom, ok := evt.(*aguievents.CustomEvent)
			if !ok || custom.Name != taskRunEventName {
				continue
			}
			card, ok := custom.Value.(TaskRunCard)
			if !ok {
				t.Errorf("custom event value = %#v, want a TaskRunCard", custom.Value)
				continue
			}
			mu.Lock()
			cards[card.TaskID] = card
			mu.Unlock()
		}
	}()

	<-m.Started()
	userKey := testsupport.OwnerUserKey(t)
	awaitTaskrunRegistryGet(t, reg, userKey, taskrunE2EThread, true)
	// 在途窗口内登记表 emit 成功（卡片进同一事件流）。
	if err := reg.emit(ctx, userKey, taskrunE2EThread, taskRunCardEvent(manual)); err != nil {
		t.Fatalf("emit while parent run in flight: want no error, got %v", err)
	}

	m.Release()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		// 事件通道关闭意味着框架已 waitForRunHooks：超时即 trackHook 未在
		// ctx.Done 后立即返回，拖住了终态。
		t.Fatal("run events channel did not close within 10s; run hooks are stuck after context done")
	}
	awaitTaskrunRegistryGet(t, reg, userKey, taskrunE2EThread, false)
	err = reg.emit(ctx, userKey, taskrunE2EThread, taskRunCardEvent(manual))
	if !errors.Is(err, ErrRunNotInFlight) {
		t.Fatalf("emit after run finished = %v, want ErrRunNotInFlight", err)
	}

	mu.Lock()
	defer mu.Unlock()
	want := map[string]TaskRunCard{"task-a": cardA, "task-b": cardB, "task-manual": manual}
	if !reflect.DeepEqual(cards, want) {
		t.Fatalf("delivered cards = %v, want %v", cards, want)
	}
}
