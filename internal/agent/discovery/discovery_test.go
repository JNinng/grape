package discovery

// 共享夹具：内存会话服务 + 带 Invocation 的执行 ctx、可记录调用的假工具。
// 用例只经两个入口工具的 CallableTool 形状驱动，断言输出与状态。

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const (
	testAppName   = "discovery-test"
	testUserID    = "t-1:7"
	testSessionID = "sess-1"
)

// fakeTool 是可记录调用参数的最小 CallableTool。
type fakeTool struct {
	name        string
	description string

	mu     sync.Mutex
	calls  [][]byte
	result any
}

func newFakeTool(name, description string) *fakeTool {
	return &fakeTool{name: name, description: description, result: map[string]any{"ok": true}}
}

func (f *fakeTool) Declaration() *tool.Declaration {
	return &tool.Declaration{
		Name:        f.name,
		Description: f.description,
		InputSchema: &tool.Schema{
			Type: "object",
			Properties: map[string]*tool.Schema{
				"query": {Type: "string"},
			},
		},
	}
}

func (f *fakeTool) Call(_ context.Context, rawArgs []byte) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]byte(nil), rawArgs...))
	return f.result, nil
}

func (f *fakeTool) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeTool) lastArgs() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return nil
	}
	return f.calls[len(f.calls)-1]
}

// fixture 持有索引、会话服务与带身份的 Invocation ctx。
type fixture struct {
	index *Index
	svc   *inmemory.SessionService
	sess  *session.Session
	ctx   context.Context
}

func newFixture(t *testing.T, preset []tool.Tool, opts ...Option) *fixture {
	t.Helper()
	svc := inmemory.NewSessionService()
	t.Cleanup(func() { _ = svc.Close() })
	ctx := context.Background()
	sess, err := svc.CreateSession(ctx,
		session.Key{AppName: testAppName, UserID: testUserID, SessionID: testSessionID}, nil)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	inv := &agent.Invocation{Session: sess, SessionService: svc}
	return &fixture{
		index: New(preset, opts...),
		svc:   svc,
		sess:  sess,
		ctx:   agent.NewInvocationContext(ctx, inv),
	}
}

// callSearch 经 discover_tools 的 CallableTool 形状执行一次。
func (f *fixture) callSearch(t *testing.T, args string) searchOutput {
	t.Helper()
	return callSearch(t, f.ctx, f.index, args)
}

func callSearch(t *testing.T, ctx context.Context, idx *Index, args string) searchOutput {
	t.Helper()
	raw, err := idx.Tools()[0].(tool.CallableTool).Call(ctx, []byte(args))
	if err != nil {
		t.Fatalf("discover_tools call: %v", err)
	}
	text, ok := raw.(string)
	if !ok {
		t.Fatalf("discover_tools result type = %T, want string", raw)
	}
	var out searchOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("unmarshal discover_tools result %q: %v", text, err)
	}
	return out
}

// searchOutput 是搜索结果的可断言投影。
type searchOutput struct {
	Status string `json:"status"`
	Tools  []struct {
		Name          string       `json:"name"`
		Description   string       `json:"description"`
		InputSchema   *tool.Schema `json:"input_schema"`
		AlreadyLoaded bool         `json:"already_loaded"`
	} `json:"tools"`
	AdditionalCandidates []string `json:"additional_candidates"`
}

func (o searchOutput) toolNames() []string {
	names := make([]string, 0, len(o.Tools))
	for _, t := range o.Tools {
		names = append(names, t.Name)
	}
	return names
}

// callTool 经 call_tool 的 CallableTool 形状执行一次。
func (f *fixture) callTool(t *testing.T, args string) map[string]any {
	t.Helper()
	raw, err := f.index.Tools()[1].(tool.CallableTool).Call(f.ctx, []byte(args))
	if err != nil {
		t.Fatalf("call_tool call: %v", err)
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

// loadedNames 读取会话内存态里的加载集合。
func (f *fixture) loadedNames(t *testing.T) []string {
	t.Helper()
	raw, ok := f.sess.GetState(DiscoveredToolsStateKey)
	if !ok || len(raw) == 0 {
		return nil
	}
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		t.Fatalf("unmarshal session state: %v", err)
	}
	return names
}

// knowledgeBox 构造单 namespace 的常用夹具。
func knowledgeBox(tools ...tool.Tool) Toolbox {
	return Toolbox{Name: "knowledge", Description: "internal knowledge base", Tools: tools}
}
