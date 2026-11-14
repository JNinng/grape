package agent

// toolsearch 接线的栈级集成测试：进程内会话存储 + 脚本化模型 + 记录型
// 模型包装器，覆盖 deferred 工具面（不下发函数工具、tool_search 加载、
// call_tool 调用）、工具箱目录下发与会话停用的调用拦截。插件自身的加载/
// 调用机制由框架 plugin/toolsearch 测试覆盖，这里只守装配语义。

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

// toolSurfaceRecorder 记录每次模型请求的最终工具面（beforeModel 之后的
// 形态）与系统提示内容，供 deferred 工具面与目录下发断言。
type toolSurfaceRecorder struct {
	inner   model.Model
	mu      sync.Mutex
	turns   [][]string // 逐轮请求下发的工具名（排序）
	prompts []string   // 逐轮系统提示内容（拼接全部 system 消息）
}

func (r *toolSurfaceRecorder) GenerateContent(ctx context.Context, req *model.Request) (<-chan *model.Response, error) {
	r.mu.Lock()
	names := make([]string, 0, len(req.Tools))
	for name := range req.Tools {
		names = append(names, name)
	}
	sort.Strings(names)
	r.turns = append(r.turns, names)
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
func (r *toolSurfaceRecorder) firstTurn() ([]string, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.turns[0], r.prompts[0]
}

// newToolSearchTestStack 在给定会话存储上装配带记录型模型的测试栈。
func newToolSearchTestStack(t *testing.T, svc session.Service, m model.Model) nethttp.Handler {
	t.Helper()
	stack, err := NewStackWithOptions(testsupport.StackConf(), nil, svc, NewVectorStore(nil),
		biz.NewUserUsecase(testsupport.NewFakeUserRepo(&biz.User{ID: testsupport.OwnerID, Status: biz.UserStatusEnabled,
			Name: "alice", Nickname: "Alice", Locale: "zh-CN"})),
		testsupport.NewStackKnowledgeSearch(), nil,
		WithModelOverride(m))
	if err != nil {
		t.Fatalf("build stack: %v", err)
	}
	t.Cleanup(stack.Close)
	return testsupport.IdentityHandler(stack.Handler(), testsupport.Tenant, testsupport.OwnerID)
}

// TestStack_when_toolsearch_wired_deferred_tools_stay_behind_search_and_call
// 验证 DispatchToolCalls 装配语义：未加载时请求只含 preset 工具与
// tool_search/call_tool 两个入口（deferred 不作为函数工具下发），系统
// 提示注入工具箱目录；tool_search 加载后经 call_tool 调用真实工具。
func TestStack_when_toolsearch_wired_deferred_tools_stay_behind_search_and_call(t *testing.T) {
	const (
		threadID = "thread-toolsearch-load"
		runID    = "run-toolsearch-load"
	)
	script := acktest.NewScriptedModel("toolsearch-script",
		acktest.Step{ToolCalls: []acktest.ToolCallSpec{{
			ID: "call-search-1", Name: "tool_search",
			Args: `{"tool_names":["list_knowledge_libraries"]}`,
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
	h := newToolSearchTestStack(t, svc, rec)

	chat := testsupport.StartChat(h, threadID, runID, "list my libraries")
	types, body := testsupport.ChatEvents(t, chat)

	if !testsupport.HasType(types, "RUN_FINISHED") {
		t.Fatalf("run must finish, types: %v\n%s", types, body)
	}
	// 两个入口各执行一次：tool_search 与 call_tool 都以 TOOL_CALL_RESULT 回传。
	if n := testsupport.CountTypes(types, "TOOL_CALL_RESULT"); n != 2 {
		t.Fatalf("tool call results = %d, want 2 (tool_search + call_tool)\n%s", n, body)
	}

	turnTools, prompt := rec.firstTurn()
	for _, want := range []string{"tool_search", "call_tool", agenttools.EchoToolName} {
		if !slices.Contains(turnTools, want) {
			t.Fatalf("turn-0 tool surface missing %q: %v", want, turnTools)
		}
	}
	for _, absent := range []string{agenttools.SearchToolName, agenttools.ListLibrariesToolName} {
		if slices.Contains(turnTools, absent) {
			t.Fatalf("turn-0 tool surface must not advertise deferred %q: %v", absent, turnTools)
		}
	}
	// 目录注入系统提示：工具箱行与 deferred 工具名出现在 system 消息里。
	if !strings.Contains(prompt, "- "+knowledgeToolboxName+" (") {
		t.Fatalf("turn-0 system prompt missing toolbox catalog row:\n%s", prompt)
	}
	if !strings.Contains(prompt, agenttools.ListLibrariesToolName) {
		t.Fatalf("turn-0 system prompt missing deferred tool name:\n%s", prompt)
	}
}

// TestStack_when_toolbox_disabled_filter_hides_and_blocks 验证用户级停用
// 的端到端效果：目录不列该工具箱（system 提示不含 deferred 工具名），直
// 接 call_tool 被权限拦截（插件默认提示文案回传模型，不落地硬错误）。
func TestStack_when_toolbox_disabled_filter_hides_and_blocks(t *testing.T) {
	const (
		threadID = "thread-toolsearch-disabled"
		runID    = "run-toolsearch-disabled"
	)
	script := acktest.NewScriptedModel("toolsearch-disabled-script",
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
	h := newToolSearchTestStack(t, svc, rec)

	chat := testsupport.StartChat(h, threadID, runID, "list my libraries")
	types, body := testsupport.ChatEvents(t, chat)

	if !testsupport.HasType(types, "RUN_FINISHED") {
		t.Fatalf("run must finish despite the block, types: %v\n%s", types, body)
	}
	// SSE 体内文案经 JSON 转义（引号呈 \\"），断言不含引号的稳定子串。
	if !strings.Contains(body, "You do not have permission to use the") ||
		!strings.Contains(body, agenttools.ListLibrariesToolName) {
		t.Fatalf("call_tool must be blocked by permission text:\n%s", body)
	}

	// 目录隐去：turn-0 system 提示不再出现工具箱行与 deferred 工具名。
	_, prompt := rec.firstTurn()
	if strings.Contains(prompt, "- "+knowledgeToolboxName+" (") {
		t.Fatalf("disabled toolbox must be hidden from the catalog:\n%s", prompt)
	}
	if strings.Contains(prompt, agenttools.ListLibrariesToolName) {
		t.Fatalf("disabled deferred tool must not appear in the catalog:\n%s", prompt)
	}
}

// TestStack_when_toolbox_run_override_blocks_and_reenables 验证 forwardedProps
// 运行覆盖的端到端效果（与思考强度同构，会话级偏好不落库）：覆盖停用后
// 目录隐去且 call_tool 被拦；用户级停用被覆盖启用时放行（运行覆盖优先）。
func TestStack_when_toolbox_run_override_blocks_and_reenables(t *testing.T) {
	const (
		threadID = "thread-toolsearch-run-override"
		runID    = "run-toolsearch-run-override"
	)
	script := acktest.NewScriptedModel("toolsearch-run-override-script",
		acktest.Step{ToolCalls: []acktest.ToolCallSpec{{
			ID: "call-dispatch-3", Name: "call_tool",
			Args: `{"tool_name":"list_knowledge_libraries","params":{}}`,
		}}},
		acktest.Step{Text: "done"},
	)
	rec := &toolSurfaceRecorder{inner: script}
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
	h := newToolSearchTestStack(t, svc, rec)

	// 运行覆盖停用：call_tool 被权限拦截，目录隐去。
	chat := testsupport.StartChatWithForwardedProps(h, threadID, runID, "list my libraries",
		`{"toolboxes":{"knowledge":false}}`)
	types, body := testsupport.ChatEvents(t, chat)
	if !testsupport.HasType(types, "RUN_FINISHED") {
		t.Fatalf("run must finish despite the block, types: %v\n%s", types, body)
	}
	if !strings.Contains(body, "You do not have permission to use the") ||
		!strings.Contains(body, agenttools.ListLibrariesToolName) {
		t.Fatalf("call_tool must be blocked by run override:\n%s", body)
	}
	_, prompt := rec.firstTurn()
	if strings.Contains(prompt, "- "+knowledgeToolboxName+" (") {
		t.Fatalf("overridden toolbox must be hidden from the catalog:\n%s", prompt)
	}

	// 运行覆盖启用（压过用户级停用）：call_tool 真实执行到工具。
	chat = testsupport.StartChatWithForwardedProps(h, threadID, runID+"-on", "list my libraries",
		`{"toolboxes":{"knowledge":true}}`)
	types, body = testsupport.ChatEvents(t, chat)
	if !testsupport.HasType(types, "RUN_FINISHED") {
		t.Fatalf("run must finish, types: %v\n%s", types, body)
	}
	// 无权限拦截文案：call_tool 放行（结果为空库列表，工具真实执行）。
	if strings.Contains(body, "You do not have permission to use the") {
		t.Fatalf("run override must re-enable the toolbox:\n%s", body)
	}
}
