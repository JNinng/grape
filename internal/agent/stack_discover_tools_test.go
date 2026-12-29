package agent

// 发现面接线的栈级集成测试：进程内会话存储 + 脚本化模型 + 记录型模型
// 包装器，覆盖 deferred 工具面（不下发函数工具、discover_tools 发现与加载、
// call_tool 调用）、首轮描述不泄露工具名与会话停用的发现/调用双拦截。
// 发现机制本身由 internal/agent/discovery 的测试覆盖，这里只守装配语义。

import (
	"context"
	nethttp "net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"grape/internal/agent/internal/testsupport"
	agenttools "grape/internal/agent/tools"
	"grape/internal/agent/toolstate"
	"grape/internal/biz"

	"github.com/jninng/trpc_agent_go_ack/acktest"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// toolSurfaceRecorder 记录每次模型请求下发的最终工具面、工具描述与系统
// 提示内容。
type toolSurfaceRecorder struct {
	inner   model.Model
	mu      sync.Mutex
	turns   [][]string          // 逐轮请求下发的工具名（排序）
	descs   []map[string]string // 逐轮工具名 → 描述
	prompts []string            // 逐轮系统提示内容（拼接全部 system 消息）
}

func (r *toolSurfaceRecorder) GenerateContent(ctx context.Context, req *model.Request) (<-chan *model.Response, error) {
	r.mu.Lock()
	names := make([]string, 0, len(req.Tools))
	descs := make(map[string]string, len(req.Tools))
	for name, t := range req.Tools {
		names = append(names, name)
		if decl := t.Declaration(); decl != nil {
			descs[name] = decl.Description
		}
	}
	sort.Strings(names)
	r.turns = append(r.turns, names)
	r.descs = append(r.descs, descs)
	var sb strings.Builder
	for _, msg := range req.Messages {
		if msg.Role == model.RoleSystem {
			sb.WriteString(msg.Content)
		}
	}
	r.prompts = append(r.prompts, sb.String())
	r.mu.Unlock()
	return r.inner.GenerateContent(ctx, req)
}

func (r *toolSurfaceRecorder) Info() model.Info { return r.inner.Info() }

// firstTurn 是请求快照的最小读侧：终态后无并发写入，直接按索引取。
func (r *toolSurfaceRecorder) firstTurn() ([]string, string, map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.turns[0], r.prompts[0], r.descs[0]
}

// newDiscoverToolsTestStack 在给定会话存储上装配带记录型模型的测试栈。
func newDiscoverToolsTestStack(t *testing.T, svc session.Service, m model.Model, opts ...StackOption) nethttp.Handler {
	t.Helper()
	stackOpts := append([]StackOption{WithModelOverride(m)}, opts...)
	stack, err := NewStackWithOptions(testsupport.StackConf(), nil, svc, NewVectorStore(nil),
		biz.NewUserUsecase(testsupport.NewFakeUserRepo(&biz.User{ID: testsupport.OwnerID, Status: biz.UserStatusEnabled,
			Name: "alice", Nickname: "Alice", Locale: "zh-CN"})),
		testsupport.NewStackKnowledgeSearch(), nil,
		stackOpts...)
	if err != nil {
		t.Fatalf("build stack: %v", err)
	}
	t.Cleanup(stack.Close)
	return testsupport.IdentityHandler(stack.Handler(), testsupport.Tenant, testsupport.OwnerID)
}

// assertNoDeferredNames 断言文本不含任何 deferred 工具名。
func assertNoDeferredNames(t *testing.T, label, text string) {
	t.Helper()
	for _, name := range []string{agenttools.DocsToolName, agenttools.ListLibrariesToolName} {
		if strings.Contains(text, name) {
			t.Fatalf("%s leaks deferred tool %q:\n%s", label, name, text)
		}
	}
}

// TestStack_when_discover_tools_wired_deferred_tools_stay_behind_search_and_call
// 验证发现面装配语义：首轮工具面只有 preset 与 discover_tools/call_tool 两个
// 入口，描述与系统提示都不含 deferred 工具名；脚本模型先发现（结果带
// input_schema）再经 call_tool 执行真实工具。
func TestStack_when_discover_tools_wired_deferred_tools_stay_behind_search_and_call(t *testing.T) {
	const (
		threadID = "thread-discover_tools-load"
		runID    = "run-discover_tools-load"
	)
	script := acktest.NewScriptedModel("discover_tools-script",
		acktest.Step{ToolCalls: []acktest.ToolCallSpec{{
			ID: "call-search-1", Name: "discover_tools",
			Args: `{"queries":["知识库","knowledge base"],"namespace":"knowledge"}`,
		}}},
		acktest.Step{ToolCalls: []acktest.ToolCallSpec{{
			ID: "call-dispatch-1", Name: "call_tool",
			Args: `{"tool_name":"list_knowledge_libraries","params":{}}`,
		}}},
		acktest.Step{Text: "loaded and dispatched"},
	)
	rec := &toolSurfaceRecorder{inner: script}
	svc, closeSessions, err := NewMemorySessionService()
	if err != nil {
		t.Fatalf("build session service: %v", err)
	}
	t.Cleanup(closeSessions)
	h := newDiscoverToolsTestStack(t, svc, rec)

	chat := testsupport.StartChat(h, threadID, runID, "list my libraries")
	types, body := testsupport.ChatEvents(t, chat)

	if !testsupport.HasType(types, "RUN_FINISHED") {
		t.Fatalf("run must finish, types: %v\n%s", types, body)
	}
	// 两个入口各执行一次：discover_tools 与 call_tool 都以 TOOL_CALL_RESULT 回传。
	if n := testsupport.CountTypes(types, "TOOL_CALL_RESULT"); n != 2 {
		t.Fatalf("tool call results = %d, want 2 (discover_tools + call_tool)\n%s", n, body)
	}

	turnTools, prompt, descs := rec.firstTurn()
	for _, want := range []string{"discover_tools", "call_tool", agenttools.EchoToolName} {
		if !slices.Contains(turnTools, want) {
			t.Fatalf("turn-0 tool surface missing %q: %v", want, turnTools)
		}
	}
	for _, absent := range []string{agenttools.DocsToolName, agenttools.ListLibrariesToolName} {
		if slices.Contains(turnTools, absent) {
			t.Fatalf("turn-0 tool surface must not advertise deferred %q: %v", absent, turnTools)
		}
	}
	// 首轮上下文不出现 deferred 工具名：系统提示与两个入口的描述都不含。
	assertNoDeferredNames(t, "turn-0 system prompt", prompt)
	assertNoDeferredNames(t, "turn-0 discover_tools description", descs["discover_tools"])
	assertNoDeferredNames(t, "turn-0 call_tool description", descs["call_tool"])
	// namespace 名可披露，是模型限定发现范围的唯一来源。
	if !strings.Contains(descs["discover_tools"], knowledgeToolboxName) {
		t.Fatalf("discover_tools description must list the namespace:\n%s", descs["discover_tools"])
	}
	// 发现结果披露名字与 input_schema（工具结果随 SSE 回传）。
	if !strings.Contains(body, agenttools.ListLibrariesToolName) || !strings.Contains(body, "input_schema") {
		t.Fatalf("discovery result must expose name and input_schema:\n%s", body)
	}
}

// TestStack_when_toolbox_disabled_search_hides_and_call_blocks 验证用户级
// 停用的端到端效果：discover_tools 搜不到（No matches），call_tool 被权限
// 拦截（英文拒绝文案回传模型，不落地硬错误）。
func TestStack_when_toolbox_disabled_search_hides_and_call_blocks(t *testing.T) {
	const (
		threadID = "thread-discover_tools-disabled"
		runID    = "run-discover_tools-disabled"
	)
	script := acktest.NewScriptedModel("discover_tools-disabled-script",
		acktest.Step{ToolCalls: []acktest.ToolCallSpec{{
			ID: "call-search-2", Name: "discover_tools",
			Args: `{"queries":["libraries"],"namespace":"knowledge"}`,
		}}},
		acktest.Step{ToolCalls: []acktest.ToolCallSpec{{
			ID: "call-dispatch-2", Name: "call_tool",
			Args: `{"tool_name":"list_knowledge_libraries","params":{}}`,
		}}},
		acktest.Step{Text: "blocked as expected"},
	)
	rec := &toolSurfaceRecorder{inner: script}
	svc, closeSessions, err := NewMemorySessionService()
	if err != nil {
		t.Fatalf("build session service: %v", err)
	}
	t.Cleanup(closeSessions)
	// 用户级停用知识库工具箱：全部会话默认关闭。
	if err := svc.UpdateUserState(context.Background(),
		session.UserKey{AppName: testsupport.AppName, UserID: testsupport.OwnerUserKey(t)},
		session.StateMap{toolstate.Key(knowledgeToolboxName): []byte("false")}); err != nil {
		t.Fatalf("seed user state: %v", err)
	}
	h := newDiscoverToolsTestStack(t, svc, rec)

	chat := testsupport.StartChat(h, threadID, runID, "list my libraries")
	types, body := testsupport.ChatEvents(t, chat)

	if !testsupport.HasType(types, "RUN_FINISHED") {
		t.Fatalf("run must finish despite the block, types: %v\n%s", types, body)
	}
	if !strings.Contains(body, "No matches") {
		t.Fatalf("disabled discover_tools must report no matches:\n%s", body)
	}
	// SSE 体内文案经 JSON 转义（引号呈 \\"），断言不含引号的稳定子串。
	if !strings.Contains(body, "You do not have permission to use the") ||
		!strings.Contains(body, agenttools.ListLibrariesToolName) {
		t.Fatalf("call_tool must be blocked by permission text:\n%s", body)
	}
	// 首轮仍不泄露 deferred 工具名；namespace 名可保留。
	_, _, descs := rec.firstTurn()
	assertNoDeferredNames(t, "turn-0 discover_tools description", descs["discover_tools"])
}

// TestStack_when_call_tool_blocked_by_permission_records_target_audit 验证
// 被权限拦下的目标工具仍落一条 error 终态审计行：工具未执行，但调用尝试
// 与拒绝原因在审计面可见（call_tool 入口本身不进入审计 wrapper）。
func TestStack_when_call_tool_blocked_by_permission_records_target_audit(t *testing.T) {
	const (
		threadID = "thread-discover_tools-block-audit"
		runID    = "run-discover_tools-block-audit"
		callID   = "call-blocked-audit"
	)
	recorder := testsupport.NewAuditRecorder()
	script := acktest.NewScriptedModel("discover_tools-block-audit",
		acktest.Step{ToolCalls: []acktest.ToolCallSpec{{
			ID: callID, Name: "call_tool",
			Args: `{"tool_name":"search_internal_docs","params":{"query":"x"}}`,
		}}},
		acktest.Step{Text: "blocked"},
	)
	svc, closeSessions, err := NewMemorySessionService()
	if err != nil {
		t.Fatalf("build session service: %v", err)
	}
	t.Cleanup(closeSessions)
	if err := svc.UpdateUserState(context.Background(),
		session.UserKey{AppName: testsupport.AppName, UserID: testsupport.OwnerUserKey(t)},
		session.StateMap{toolstate.Key(knowledgeToolboxName): []byte("false")}); err != nil {
		t.Fatalf("seed user state: %v", err)
	}
	h := newDiscoverToolsTestStack(t, svc, script, WithAuditHook(recorder))

	chat := testsupport.StartChat(h, threadID, runID, "search docs")
	types, body := testsupport.ChatEvents(t, chat)
	if !testsupport.HasType(types, "RUN_FINISHED") {
		t.Fatalf("run must finish, types: %v\n%s", types, body)
	}

	rows, _, _ := recorder.Snapshot()
	if len(rows) != 1 {
		t.Fatalf("audit rows = %d, want 1 blocked target row", len(rows))
	}
	row := rows[0]
	if row.ToolName != agenttools.DocsToolName {
		t.Fatalf("audit tool name = %q, want %q", row.ToolName, agenttools.DocsToolName)
	}
	if row.ToolCallID != callID {
		t.Fatalf("audit call id = %q, want %q", row.ToolCallID, callID)
	}
	if row.Status != biz.ToolCallStatusError {
		t.Fatalf("audit status = %q, want error", row.Status)
	}
	if !strings.Contains(row.ArgumentsSummary, `"query":"x"`) {
		t.Fatalf("audit args = %q, want forwarded params", row.ArgumentsSummary)
	}
	if !strings.Contains(row.ResultSummary, "do not have permission") {
		t.Fatalf("audit result = %q, want denial reason", row.ResultSummary)
	}
}

// TestStack_when_toolbox_run_override_blocks_and_reenables 验证 forwardedProps
// 运行覆盖的端到端效果（与思考强度同构，会话级偏好不落库）：覆盖停用时
// 搜索无结果且 call_tool 被拦；覆盖启用压过用户级停用，发现与调用均放行。
func TestStack_when_toolbox_run_override_blocks_and_reenables(t *testing.T) {
	const threadID = "thread-discover_tools-run-override"
	svc, closeSessions, err := NewMemorySessionService()
	if err != nil {
		t.Fatalf("build session service: %v", err)
	}
	t.Cleanup(closeSessions)
	// 用户级停用：运行覆盖启用必须能压过它。
	if err := svc.UpdateUserState(context.Background(),
		session.UserKey{AppName: testsupport.AppName, UserID: testsupport.OwnerUserKey(t)},
		session.StateMap{toolstate.Key(knowledgeToolboxName): []byte("false")}); err != nil {
		t.Fatalf("seed user state: %v", err)
	}

	// 运行覆盖停用：搜索无结果，call_tool 被权限拦截。第二次运行共用同一
	// 会话历史，脚本模型必须按模型调用序数推进（acktest.ScriptedModel 以
	// RoleTool 消息数取步，跨运行会跳过首步）。
	h1 := newDiscoverToolsTestStack(t, svc, newCallScriptModel(
		acktest.Step{ToolCalls: []acktest.ToolCallSpec{{
			ID: "call-search-off", Name: "discover_tools",
			Args: `{"queries":["libraries"],"namespace":"knowledge"}`,
		}}},
		acktest.Step{ToolCalls: []acktest.ToolCallSpec{{
			ID: "call-dispatch-off", Name: "call_tool",
			Args: `{"tool_name":"list_knowledge_libraries","params":{}}`,
		}}},
		acktest.Step{Text: "done"},
	))
	chat := testsupport.StartChatWithForwardedProps(h1, threadID, "run-off", "list my libraries",
		`{"toolboxes":{"knowledge":false}}`)
	types, body := testsupport.ChatEvents(t, chat)
	if !testsupport.HasType(types, "RUN_FINISHED") {
		t.Fatalf("run must finish despite the block, types: %v\n%s", types, body)
	}
	if !strings.Contains(body, "No matches") {
		t.Fatalf("run override disable must hide tools from search:\n%s", body)
	}
	if !strings.Contains(body, "You do not have permission to use the") {
		t.Fatalf("call_tool must be blocked by run override:\n%s", body)
	}

	// 运行覆盖启用（压过用户级停用）：发现与调用都放行，真实工具被执行。
	h2 := newDiscoverToolsTestStack(t, svc, newCallScriptModel(
		acktest.Step{ToolCalls: []acktest.ToolCallSpec{{
			ID: "call-search-on", Name: "discover_tools",
			Args: `{"tool_names":["list_knowledge_libraries"]}`,
		}}},
		acktest.Step{ToolCalls: []acktest.ToolCallSpec{{
			ID: "call-dispatch-on", Name: "call_tool",
			Args: `{"tool_name":"list_knowledge_libraries","params":{}}`,
		}}},
		acktest.Step{Text: "done"},
	))
	chat = testsupport.StartChatWithForwardedProps(h2, threadID, "run-on", "list my libraries",
		`{"toolboxes":{"knowledge":true}}`)
	types, body = testsupport.ChatEvents(t, chat)
	if !testsupport.HasType(types, "RUN_FINISHED") {
		t.Fatalf("run must finish, types: %v\n%s", types, body)
	}
	if strings.Contains(body, "You do not have permission to use the") ||
		strings.Contains(body, "is not loaded yet") {
		t.Fatalf("run override must re-enable discovery and execution:\n%s", body)
	}
	if n := testsupport.CountTypes(types, "TOOL_CALL_RESULT"); n != 2 {
		t.Fatalf("tool call results = %d, want 2 after re-enable\n%s", n, body)
	}
}
