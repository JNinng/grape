package discovery

import (
	"context"
	"strings"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// TestCallTool_when_unknown_name_returns_search_hint 验证未知名拒绝文案
// 引导模型先用 discover_tools。
func TestCallTool_when_unknown_name_returns_search_hint(t *testing.T) {
	f := newFixture(t, nil, WithToolboxes([]Toolbox{knowledgeBox(
		newFakeTool("search_internal_docs", "search docs"),
	)}))
	res := f.callTool(t, `{"tool_name":"no_such_tool","params":{}}`)
	if res["status"] != "error" {
		t.Fatalf("status = %v, want error", res["status"])
	}
	msg, _ := res["message"].(string)
	if !strings.Contains(msg, "Unknown tool") || !strings.Contains(msg, "discover_tools") {
		t.Fatalf("unknown-name message = %q, want search hint", msg)
	}
}

// TestCallTool_when_tool_not_loaded_returns_tool_names_hint 验证未加载拒绝
// 文案包含精确的 tool_names 引导，且不会执行真实工具。
func TestCallTool_when_tool_not_loaded_returns_tool_names_hint(t *testing.T) {
	real := newFakeTool("search_internal_docs", "search docs")
	f := newFixture(t, nil, WithToolboxes([]Toolbox{knowledgeBox(real)}))
	res := f.callTool(t, `{"tool_name":"search_internal_docs","params":{"query":"x"}}`)
	if res["status"] != "error" {
		t.Fatalf("status = %v, want error", res["status"])
	}
	msg, _ := res["message"].(string)
	if !strings.Contains(msg, "is not loaded yet") ||
		!strings.Contains(msg, `tool_names=["search_internal_docs"]`) {
		t.Fatalf("unloaded message = %q, want tool_names hint", msg)
	}
	if real.callCount() != 0 {
		t.Fatalf("real tool called %d times before load, want 0", real.callCount())
	}
}

// TestCallTool_when_permission_denied_returns_permission_message 验证权限
// 先于已加载校验，且不透露 tool_names 加载引导。
func TestCallTool_when_permission_denied_returns_permission_message(t *testing.T) {
	filter := func(_ context.Context, names []string) map[string]bool {
		out := make(map[string]bool, len(names))
		for _, name := range names {
			out[name] = false
		}
		return out
	}
	f := newFixture(t, nil,
		WithToolboxes([]Toolbox{knowledgeBox(newFakeTool("search_internal_docs", "search docs"))}),
		WithPermissionFilter(filter),
	)
	res := f.callTool(t, `{"tool_name":"search_internal_docs","params":{}}`)
	msg, _ := res["message"].(string)
	if !strings.Contains(msg, "do not have permission") {
		t.Fatalf("permission message = %q", msg)
	}
	if strings.Contains(msg, "is not loaded yet") {
		t.Fatalf("permission denial must not leak load hint: %q", msg)
	}
}

// TestCallTool_when_loaded_forwards_params_and_result 验证加载后 call_tool
// 把 params 原样交给真实工具并透传结果。
func TestCallTool_when_loaded_forwards_params_and_result(t *testing.T) {
	real := newFakeTool("search_internal_docs", "search docs")
	real.result = map[string]any{"hit": "doc-1"}
	f := newFixture(t, nil, WithToolboxes([]Toolbox{knowledgeBox(real)}))

	f.callSearch(t, `{"tool_names":["search_internal_docs"]}`)
	res := f.callTool(t, `{"tool_name":"search_internal_docs","params":{"query":"policy"}}`)

	if real.callCount() != 1 {
		t.Fatalf("real tool calls = %d, want 1", real.callCount())
	}
	if got := string(real.lastArgs()); got != `{"query":"policy"}` {
		t.Fatalf("forwarded params = %s", got)
	}
	if res["hit"] != "doc-1" {
		t.Fatalf("forwarded result = %v, want hit=doc-1", res)
	}
}

// TestCallTool_when_params_omitted_forwards_empty_object 验证 params 缺省
// 按空对象转发，不触发编码错误。
func TestCallTool_when_params_omitted_forwards_empty_object(t *testing.T) {
	real := newFakeTool("search_internal_docs", "search docs")
	f := newFixture(t, nil, WithToolboxes([]Toolbox{knowledgeBox(real)}))
	f.callSearch(t, `{"tool_names":["search_internal_docs"]}`)

	f.callTool(t, `{"tool_name":"search_internal_docs"}`)
	if got := string(real.lastArgs()); got != `{}` {
		t.Fatalf("forwarded params = %s, want {}", got)
	}
}

// TestCallTool_when_invocation_missing_fails_closed 验证取不到 Invocation
// 时 deferred 工具视为未加载，不执行。
func TestCallTool_when_invocation_missing_fails_closed(t *testing.T) {
	real := newFakeTool("search_internal_docs", "search docs")
	idx := New(nil, WithToolboxes([]Toolbox{knowledgeBox(real)}))
	raw, err := idx.Tools()[1].(tool.CallableTool).Call(context.Background(),
		[]byte(`{"tool_name":"search_internal_docs","params":{}}`))
	if err != nil {
		t.Fatalf("call_tool: %v", err)
	}
	res, _ := raw.(map[string]any)
	msg, _ := res["message"].(string)
	if !strings.Contains(msg, "is not loaded yet") {
		t.Fatalf("missing invocation message = %q, want fail-closed", msg)
	}
	if real.callCount() != 0 {
		t.Fatalf("real tool called %d times, want 0", real.callCount())
	}
}

// TestCallTool_when_permission_denied_reports_blocked_target 验证权限拦截
// 时观察面收到目标工具名、调用 ID、参数与拒绝原因（供装配层写审计行）。
func TestCallTool_when_permission_denied_reports_blocked_target(t *testing.T) {
	filter := func(_ context.Context, names []string) map[string]bool {
		out := make(map[string]bool, len(names))
		for _, name := range names {
			out[name] = false
		}
		return out
	}
	var blocked []BlockedCall
	obs := func(_ context.Context, call BlockedCall) { blocked = append(blocked, call) }
	f := newFixture(t, nil,
		WithToolboxes([]Toolbox{knowledgeBox(newFakeTool("search_internal_docs", "search docs"))}),
		WithPermissionFilter(filter),
		WithBlockedObserver(obs),
	)
	f.ctx = context.WithValue(f.ctx, tool.ContextKeyToolCallID{}, "call-blocked-1")

	f.callTool(t, `{"tool_name":"search_internal_docs","params":{"query":"x"}}`)

	if len(blocked) != 1 {
		t.Fatalf("blocked reports = %d, want 1", len(blocked))
	}
	got := blocked[0]
	if got.ToolName != "search_internal_docs" {
		t.Fatalf("blocked tool = %q", got.ToolName)
	}
	if got.ToolCallID != "call-blocked-1" {
		t.Fatalf("blocked call id = %q", got.ToolCallID)
	}
	if got.Arguments != `{"query":"x"}` {
		t.Fatalf("blocked args = %q", got.Arguments)
	}
	if !strings.Contains(got.Message, "do not have permission") {
		t.Fatalf("blocked message = %q", got.Message)
	}
}

// TestCallTool_when_unloaded_reports_blocked_target 验证未加载拦截同样进入
// 观察面（工具已解析成功，只是尚未加载）。
func TestCallTool_when_unloaded_reports_blocked_target(t *testing.T) {
	var blocked []BlockedCall
	obs := func(_ context.Context, call BlockedCall) { blocked = append(blocked, call) }
	f := newFixture(t, nil,
		WithToolboxes([]Toolbox{knowledgeBox(newFakeTool("search_internal_docs", "search docs"))}),
		WithBlockedObserver(obs),
	)
	f.ctx = context.WithValue(f.ctx, tool.ContextKeyToolCallID{}, "call-unloaded-1")

	f.callTool(t, `{"tool_name":"search_internal_docs","params":{}}`)

	if len(blocked) != 1 || !strings.Contains(blocked[0].Message, "is not loaded yet") {
		t.Fatalf("blocked reports = %+v, want unloaded rejection", blocked)
	}
}

// TestCallTool_when_executed_does_not_report_blocked 验证成功执行不触发
// 拦截观察面（它只覆盖未执行的拒绝路径）。
func TestCallTool_when_executed_does_not_report_blocked(t *testing.T) {
	var blocked []BlockedCall
	obs := func(_ context.Context, call BlockedCall) { blocked = append(blocked, call) }
	f := newFixture(t, nil,
		WithToolboxes([]Toolbox{knowledgeBox(newFakeTool("search_internal_docs", "search docs"))}),
		WithBlockedObserver(obs),
	)
	f.callSearch(t, `{"tool_names":["search_internal_docs"]}`)
	f.callTool(t, `{"tool_name":"search_internal_docs","params":{}}`)

	if len(blocked) != 0 {
		t.Fatalf("executed call must not report blocked, got %+v", blocked)
	}
}

// TestCallTool_when_unknown_name_does_not_report_blocked 验证未知名字不进入
// 拦截观察面：索引里没有真实目标工具，审计行无从构造。
func TestCallTool_when_unknown_name_does_not_report_blocked(t *testing.T) {
	var blocked []BlockedCall
	obs := func(_ context.Context, call BlockedCall) { blocked = append(blocked, call) }
	f := newFixture(t, nil,
		WithToolboxes([]Toolbox{knowledgeBox(newFakeTool("search_internal_docs", "search docs"))}),
		WithBlockedObserver(obs),
	)
	f.callTool(t, `{"tool_name":"no_such_tool","params":{}}`)
	if len(blocked) != 0 {
		t.Fatalf("unknown name must not report blocked, got %+v", blocked)
	}
}

// TestCallTool_when_name_case_differs_resolves_canonical 验证名字大小写
// 不敏感并转发到规范名对应的工具。
func TestCallTool_when_name_case_differs_resolves_canonical(t *testing.T) {
	real := newFakeTool("search_internal_docs", "search docs")
	f := newFixture(t, nil, WithToolboxes([]Toolbox{knowledgeBox(real)}))
	f.callSearch(t, `{"tool_names":["search_internal_docs"]}`)

	res := f.callTool(t, `{"tool_name":"SEARCH_INTERNAL_DOCS","params":{}}`)
	if res["status"] == "error" {
		t.Fatalf("case-insensitive call failed: %v", res)
	}
	if real.callCount() != 1 {
		t.Fatalf("real tool calls = %d, want 1", real.callCount())
	}
}
