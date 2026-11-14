package agent

// toolbox 直测：三级启停解析的优先级（运行覆盖 > 用户级 > 缺省）、用户
// 级写/清落框架会话服务、权限过滤器在各态的放行与拦截。运行覆盖来自
// forwardedProps（由运行选项解析器写入 RuntimeState），会话存储用框架
// inmemory 实现（用户级读写语义与生产 postgres 同契约）。

import (
	"context"
	"testing"

	"grape/internal/agent/internal/testsupport"
	"grape/internal/agent/toolstate"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/server/agui/adapter"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

const toolboxTestApp = "grape-agent"

// newToolboxFixture 组装直测件：真实 inmemory 会话存储 + 启停读写面。
func newToolboxFixture(t *testing.T) (*toolboxControl, *inmemory.SessionService) {
	t.Helper()
	memory := inmemory.NewSessionService()
	t.Cleanup(func() { _ = memory.Close() })
	return &toolboxControl{sessions: memory, appName: toolboxTestApp}, memory
}

// invWithOverrides 构造带运行覆盖的 Invocation（模拟运行选项解析器把
// forwardedProps 覆盖写入 RuntimeState 后的形态）。
func invWithOverrides(overrides map[string]bool) *agent.Invocation {
	inv := &agent.Invocation{}
	inv.RunOptions.RuntimeState = map[string]any{toolboxOverridesRuntimeKey: overrides}
	return inv
}

// TestResolveToolboxEnabled_defaults_to_enabled 验证均未设置时缺省启用
// （保持既有行为），来源与命中标志为空。
func TestResolveToolboxEnabled_defaults_to_enabled(t *testing.T) {
	ctrl, _ := newToolboxFixture(t)
	enabled, source, found := ctrl.resolveToolboxEnabled(context.Background(), &agent.Invocation{}, knowledgeToolboxName)
	if !enabled || found || source != "" {
		t.Fatalf("resolve = (%v, %q, %v), want (true, \"\", false)", enabled, source, found)
	}
}

// TestResolveToolboxEnabled_run_overrides_user 验证读取优先级：运行覆盖
// 命中即用运行覆盖；覆盖未含该工具箱时回落用户级；均未设置走缺省。
func TestResolveToolboxEnabled_run_overrides_user(t *testing.T) {
	ctrl, memory := newToolboxFixture(t)
	ctx := context.Background()
	userKey := testsupport.OwnerUserKey(t)

	// 用户级显式停用。
	if err := memory.UpdateUserState(ctx, session.UserKey{AppName: toolboxTestApp, UserID: userKey},
		session.StateMap{toolstate.Key(knowledgeToolboxName): []byte("false")}); err != nil {
		t.Fatalf("seed user state: %v", err)
	}
	// 运行覆盖未含 knowledge：回落用户级停用（invocation 带会话身份）。
	inv := invWithOverrides(map[string]bool{"other-toolbox": true})
	inv.Session = session.NewSession(toolboxTestApp, userKey, "s-2")
	enabled, source, found := ctrl.resolveToolboxEnabled(ctx, inv, knowledgeToolboxName)
	if enabled || source != "user" || !found {
		t.Fatalf("user-level fallback = (%v, %q, %v), want (false, user, true)", enabled, source, found)
	}

	// 运行覆盖显式启用覆盖用户级停用。
	inv = invWithOverrides(map[string]bool{knowledgeToolboxName: true})
	enabled, source, _ = ctrl.resolveToolboxEnabled(ctx, inv, knowledgeToolboxName)
	if !enabled || source != "run" {
		t.Fatalf("run override = (%v, %q), want (true, run)", enabled, source)
	}

	// 运行覆盖显式停用同样生效。
	inv = invWithOverrides(map[string]bool{knowledgeToolboxName: false})
	enabled, source, _ = ctrl.resolveToolboxEnabled(ctx, inv, knowledgeToolboxName)
	if enabled || source != "run" {
		t.Fatalf("run override disable = (%v, %q), want (false, run)", enabled, source)
	}
}

// TestResolveToolboxEnabled_user_level_via_db 验证用户级值经
// ListUserStates 现场读取（无会话存储的 Invocation 不 panic）。
func TestResolveToolboxEnabled_user_level_via_db(t *testing.T) {
	ctrl, memory := newToolboxFixture(t)
	ctx := context.Background()
	userKey := testsupport.OwnerUserKey(t)
	if err := memory.UpdateUserState(ctx, session.UserKey{AppName: toolboxTestApp, UserID: userKey},
		session.StateMap{toolstate.Key(knowledgeToolboxName): []byte("false")}); err != nil {
		t.Fatalf("seed user state: %v", err)
	}
	// Session 带 userKey 身份（运行期形态），无运行覆盖。
	inv := &agent.Invocation{Session: session.NewSession(toolboxTestApp, userKey, "s-1")}
	enabled, source, found := ctrl.resolveToolboxEnabled(ctx, inv, knowledgeToolboxName)
	if enabled || source != "user" || !found {
		t.Fatalf("user-level = (%v, %q, %v), want (false, user, true)", enabled, source, found)
	}
}

// TestToolboxControl_user_write_and_reset 验证用户级写/清经
// UpdateUserState / DeleteUserState 落库。
func TestToolboxControl_user_write_and_reset(t *testing.T) {
	ctrl, memory := newToolboxFixture(t)
	ctx := context.Background()
	userKey := testsupport.OwnerUserKey(t)

	if err := ctrl.setUserToolboxEnabled(ctx, userKey, knowledgeToolboxName, false); err != nil {
		t.Fatalf("set user disabled: %v", err)
	}
	states, err := memory.ListUserStates(ctx, session.UserKey{AppName: toolboxTestApp, UserID: userKey})
	if err != nil {
		t.Fatalf("list user states: %v", err)
	}
	if v, ok := toolstate.Parse(states[toolstate.Key(knowledgeToolboxName)]); !ok || v {
		t.Fatalf("persisted user value = %q, want false", states[toolstate.Key(knowledgeToolboxName)])
	}
	if err := ctrl.resetUserToolboxEnabled(ctx, userKey, knowledgeToolboxName); err != nil {
		t.Fatalf("reset user: %v", err)
	}
	states, err = memory.ListUserStates(ctx, session.UserKey{AppName: toolboxTestApp, UserID: userKey})
	if err != nil {
		t.Fatalf("list user states: %v", err)
	}
	if _, ok := toolstate.Parse(states[toolstate.Key(knowledgeToolboxName)]); ok {
		t.Fatalf("user value not cleared: %v", states[toolstate.Key(knowledgeToolboxName)])
	}
}

// TestToolboxFilter_scopes_and_fail_closed 验证权限过滤器：名单外恒放
// 行；名单内按三级解析放行/拦截；无 Invocation fail-closed 拦截。
func TestToolboxFilter_scopes_and_fail_closed(t *testing.T) {
	ctrl, _ := newToolboxFixture(t)
	filter := ctrl.filter(knowledgeToolboxName, []string{"search_internal_docs", "list_knowledge_libraries"})

	// 无 Invocation：deferred fail-closed=false，preset 恒放行。
	got := filter(context.Background(), []string{"search_internal_docs", "echo"})
	if got["search_internal_docs"] || !got["echo"] {
		t.Fatalf("no invocation: got %v, want deferred=false preset=true", got)
	}

	// 运行覆盖停用：名单内全部拦截。
	invCtx := agent.NewInvocationContext(context.Background(), invWithOverrides(map[string]bool{knowledgeToolboxName: false}))
	got = filter(invCtx, []string{"search_internal_docs", "list_knowledge_libraries", "echo"})
	if got["search_internal_docs"] || got["list_knowledge_libraries"] || !got["echo"] {
		t.Fatalf("disabled: got %v, want deferred=false preset=true", got)
	}

	// 运行覆盖恢复启用：放行。
	invCtx = agent.NewInvocationContext(context.Background(), invWithOverrides(map[string]bool{knowledgeToolboxName: true}))
	got = filter(invCtx, []string{"search_internal_docs"})
	if !got["search_internal_docs"] {
		t.Fatalf("enabled: got %v, want deferred=true", got)
	}
}

// TestToolboxOverrides_from_forwarded_props 验证 forwardedProps 解析的
// 封闭形状：对象内仅收布尔值，非对象/空覆盖按未指定处理。
func TestToolboxOverrides_from_forwarded_props(t *testing.T) {
	if got := toolboxOverridesFromForwardedProps(nil); got != nil {
		t.Fatalf("nil input = %v, want nil", got)
	}
	if got := toolboxOverridesFromForwardedProps(&adapter.RunAgentInput{}); got != nil {
		t.Fatalf("no props = %v, want nil", got)
	}
	if got := toolboxOverridesFromForwardedProps(&adapter.RunAgentInput{ForwardedProps: "off"}); got != nil {
		t.Fatalf("non-object props = %v, want nil", got)
	}
	if got := toolboxOverridesFromForwardedProps(&adapter.RunAgentInput{ForwardedProps: map[string]any{
		toolboxOverridesForwardedProp: "yes",
	}}); got != nil {
		t.Fatalf("non-object override = %v, want nil", got)
	}
	got := toolboxOverridesFromForwardedProps(&adapter.RunAgentInput{ForwardedProps: map[string]any{
		toolboxOverridesForwardedProp: map[string]any{"knowledge": true, "other": "off"},
	}})
	if len(got) != 1 || !got["knowledge"] {
		t.Fatalf("overrides = %v, want only knowledge=true", got)
	}
}
