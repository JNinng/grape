package agent

// discovery 状态持久化 PG 集成测试：加载集合的双写（SetState +
// UpdateSessionState）必须让重启后的新 session.Service 还原已加载工具；
// 只写内存态的对照组在重载后判未加载。套件与环境变量门控见 README「测试」。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"grape/internal/agent/discovery"

	frameagent "trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// pgDiscoveryToolName 是 PG 用例的 deferred 探针工具名。
const pgDiscoveryToolName = "pg_discovery_probe"

// pgDiscoveryTool 是只回显入参的最小 CallableTool，验证 call_tool 的真实
// 转发面（不触达任何业务存储）。
type pgDiscoveryTool struct{}

func (pgDiscoveryTool) Declaration() *tool.Declaration {
	return &tool.Declaration{
		Name:        pgDiscoveryToolName,
		Description: "probe tool for discovery persistence tests",
		InputSchema: &tool.Schema{
			Type:       "object",
			Properties: map[string]*tool.Schema{"query": {Type: "string"}},
		},
	}
}

func (pgDiscoveryTool) Call(_ context.Context, rawArgs []byte) (any, error) {
	return map[string]any{"echo": string(rawArgs)}, nil
}

// pgDiscoveryIndex 构造单 namespace 的发现索引。
func pgDiscoveryIndex() *discovery.Index {
	return discovery.New(nil, discovery.WithToolboxes([]discovery.Toolbox{{
		Name:        "knowledge",
		Description: "internal knowledge base",
		Tools:       []tool.Tool{pgDiscoveryTool{}},
	}}))
}

// pgLoad 经 discover_tools 精确加载探针工具。
func pgLoad(t *testing.T, idx *discovery.Index, ctx context.Context) {
	t.Helper()
	raw, err := idx.Tools()[0].(tool.CallableTool).Call(ctx,
		[]byte(`{"tool_names":["`+pgDiscoveryToolName+`"]}`))
	if err != nil {
		t.Fatalf("discover_tools: %v", err)
	}
	text, ok := raw.(string)
	if !ok || !strings.Contains(text, pgDiscoveryToolName) {
		t.Fatalf("discover_tools result = %v, want load of %s", raw, pgDiscoveryToolName)
	}
}

// pgCallDispatch 经 call_tool 调用探针工具，返回结构化结果。
func pgCallDispatch(t *testing.T, idx *discovery.Index, ctx context.Context) map[string]any {
	t.Helper()
	raw, err := idx.Tools()[1].(tool.CallableTool).Call(ctx,
		[]byte(`{"tool_name":"`+pgDiscoveryToolName+`","params":{"query":"x"}}`))
	if err != nil {
		t.Fatalf("call_tool: %v", err)
	}
	if m, ok := raw.(map[string]any); ok {
		return m
	}
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("marshal call_tool result: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("unmarshal call_tool result: %v", err)
	}
	return m
}

// TestPGDiscovery_when_loaded_state_persisted_call_tool_succeeds_after_rebuild
// 验证双写的落库侧：加载后关闭服务、重建新实例（模拟重启），新服务
// GetSession 还原的会话直接可 call_tool，无需重新发现。
func TestPGDiscovery_when_loaded_state_persisted_call_tool_succeeds_after_rebuild(t *testing.T) {
	dsn := sessionSetupDatabase(t)
	ctx := sessionIdentityContext()
	const sessID = "sess-discovery-persist"

	svc, cleanup := sessionSvcUnderTest(t, dsn, 0)
	sess, err := svc.CreateSession(ctx, sessionKey(sessID), nil)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	idx := pgDiscoveryIndex()
	pgLoad(t, idx, frameagent.NewInvocationContext(ctx,
		&frameagent.Invocation{Session: sess, SessionService: svc}))

	// 关闭旧服务（新连接池）：等价进程重启。
	cleanup()

	svc2, cleanup2 := sessionSvcUnderTest(t, dsn, 0)
	defer cleanup2()
	reloaded, err := svc2.GetSession(ctx, sessionKey(sessID))
	if err != nil {
		t.Fatalf("get session after rebuild: %v", err)
	}
	if reloaded == nil {
		t.Fatal("session missing after rebuild")
	}
	res := pgCallDispatch(t, idx, frameagent.NewInvocationContext(ctx,
		&frameagent.Invocation{Session: reloaded, SessionService: svc2}))
	if got, _ := res["echo"].(string); !strings.Contains(got, `"query":"x"`) {
		t.Fatalf("call_tool result = %v, want forwarded params after reload", res)
	}
}

// TestPGDiscovery_when_state_only_in_memory_call_tool_fails_after_rebuild
// 验证对照：只 SetState 不 UpdateSessionState 时，重启后加载集合丢失，
// call_tool 判未加载——双写缺一不可。
func TestPGDiscovery_when_state_only_in_memory_call_tool_fails_after_rebuild(t *testing.T) {
	dsn := sessionSetupDatabase(t)
	ctx := sessionIdentityContext()
	const sessID = "sess-discovery-memory-only"

	svc, cleanup := sessionSvcUnderTest(t, dsn, 0)
	sess, err := svc.CreateSession(ctx, sessionKey(sessID), nil)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	data, err := json.Marshal([]string{pgDiscoveryToolName})
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	sess.SetState(discovery.DiscoveredToolsStateKey, data)
	cleanup()

	svc2, cleanup2 := sessionSvcUnderTest(t, dsn, 0)
	defer cleanup2()
	reloaded, err := svc2.GetSession(ctx, sessionKey(sessID))
	if err != nil {
		t.Fatalf("get session after rebuild: %v", err)
	}
	idx := pgDiscoveryIndex()
	res := pgCallDispatch(t, idx, frameagent.NewInvocationContext(ctx,
		&frameagent.Invocation{Session: reloaded, SessionService: svc2}))
	msg, _ := res["message"].(string)
	if !strings.Contains(msg, "is not loaded yet") {
		t.Fatalf("call_tool after memory-only state = %v, want not-loaded rejection", res)
	}
}
